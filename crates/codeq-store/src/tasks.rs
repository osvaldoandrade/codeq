//! Creates, claims and finishes tasks.

use std::collections::{HashMap, VecDeque};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};

use async_trait::async_trait;
use codeq_domain::{Attempt, Location, ResultRecord, Task, TaskStatus};
use codeq_encoding::WallTime;
use codeq_engine::{Batch, Store};
use codeq_keys as keys;
use codeq_ports::{NewTask, Submission, TaskError, TaskStore};
use jiff::tz::TimeZone;
use jiff::{SignedDuration, Timestamp};
use uuid::Uuid;

use crate::error::{Result, StoreError};
use crate::stripes::Stripes;

const PRIORITIES: usize = 10;

/// A place in a queue that may lead to a ready task.
#[derive(Debug)]
struct Hint {
    sequence: u64,
    id: String,
}

type Lanes = [VecDeque<Hint>; PRIORITIES];

/// The tasks of one store.
///
/// Every change reads and commits under the stripe of its task. What the memory knows changes
/// after the commit and never before: a hint leads to a task that is stored. So a change must
/// run to its end once it has begun, and callers run it in a task of its own.
#[derive(Debug)]
pub struct Tasks {
    store: Arc<Store>,
    stripes: Stripes,
    sequence: AtomicU64,
    /// The ready tasks of each command and tenant, the first one first.
    ready: Mutex<HashMap<(String, String), Lanes>>,
    zone: TimeZone,
}

impl Tasks {
    /// Reads from the store which tasks are ready.
    pub fn open(store: Arc<Store>, zone: TimeZone) -> Result<Self> {
        let mut ready: HashMap<(String, String), Lanes> = HashMap::new();
        let mut last = 0;
        let (start, end) = keys::all_queues();
        for (key, _) in store.entries(&start, &end)? {
            let Some(entry) = keys::read_pending(&key) else {
                continue;
            };
            last = last.max(entry.sequence);
            let lanes = ready.entry((entry.command, entry.tenant)).or_default();
            if let Some(lane) = lanes.get_mut(usize::from(entry.priority)) {
                lane.push_back(Hint {
                    sequence: entry.sequence,
                    id: entry.id,
                });
            }
        }
        let sequence = AtomicU64::new(last);
        Ok(Self {
            store,
            stripes: Stripes::new(),
            sequence,
            ready: Mutex::new(ready),
            zone,
        })
    }

    /// Returns a task of a tenant.
    pub fn get(&self, id: &str, tenant: &str) -> Result<Task> {
        let task = self.read(id)?.filter(|task| task.tenant_id == tenant);
        Ok(task.ok_or(TaskError::NotFound)?)
    }

    async fn create_task(&self, new: NewTask) -> Result<Task> {
        let now = self.now();
        let task = Task {
            id: Uuid::now_v7().to_string(),
            command: new.command,
            payload: new.payload,
            priority: u32::from(new.priority),
            webhook: String::new(),
            metadata: Default::default(),
            status: TaskStatus::Pending,
            last_known_location: Some(Location::Pending),
            worker_id: String::new(),
            lease_until: String::new(),
            claimed_at: None,
            attempts: 0,
            max_attempts: new.max_attempts,
            error: String::new(),
            result_key: String::new(),
            tenant_id: new.tenant,
            created_at: now,
            updated_at: now,
            finished_at: None,
            progress: None,
            attempt_log: Vec::new(),
        };
        let sequence = self.sequence.fetch_add(1, Ordering::Relaxed) + 1;
        let mut batch = Batch::new();
        batch.set(&keys::task(&task.id), &encode(&task.id, &task)?)?;
        let entry = keys::pending(
            &task.command,
            &task.tenant_id,
            new.priority,
            sequence,
            &task.id,
        );
        batch.set(&entry, b"")?;
        self.store.commit(batch).await?;
        let queue = (task.command.to_lowercase(), task.tenant_id.clone());
        self.ready().entry(queue).or_default()[usize::from(new.priority)].push_back(Hint {
            sequence,
            id: task.id.clone(),
        });
        Ok(task)
    }

    async fn claim_next(
        &self,
        worker: &str,
        tenant: &str,
        commands: &[String],
        lease: SignedDuration,
    ) -> Result<Option<Task>> {
        for command in commands {
            let queue = (command.to_lowercase(), tenant.to_owned());
            while let Some((priority, hint)) = self.next(&queue) {
                let taken = self.lease(worker, &queue, priority, &hint, lease).await;
                if taken.is_err() {
                    // The task is still ready.
                    self.ready().entry(queue.clone()).or_default()[priority].push_front(hint);
                }
                if let Some(task) = taken? {
                    return Ok(Some(task));
                }
            }
        }
        Ok(None)
    }

    async fn finish(&self, submission: Submission) -> Result<ResultRecord> {
        let Submission {
            id,
            worker,
            tenant,
            status,
            result,
            error,
        } = submission;
        let _stripe = self.stripes.lock(&id).await;
        let mut task = self
            .read(&id)?
            .filter(|t| t.tenant_id == tenant)
            .ok_or(TaskError::NotFound)?;
        if task.status != TaskStatus::InProgress {
            return Err(TaskError::NotInProgress.into());
        }
        if task.worker_id != worker {
            return Err(TaskError::NotLeaseOwner.into());
        }
        let now = self.now();
        let record = ResultRecord {
            task_id: id,
            status,
            result,
            error,
            completed_at: now,
        };
        task.attempt_log.push(Attempt {
            n: task.attempts,
            worker_id: std::mem::take(&mut task.worker_id),
            claimed_at: task.claimed_at.take(),
            ended_at: now,
            outcome: status.as_str().into(),
            error: record.error.clone(),
        });
        task.lease_until.clear();
        (task.status, task.error) = (status, record.error.clone());
        task.last_known_location = Some(Location::Nowhere);
        task.result_key = "codeq:results".into();
        (task.updated_at, task.finished_at) = (now, Some(now));
        let second = u64::try_from(now.instant().as_second()).unwrap_or_default();
        let mut batch = Batch::new();
        batch.set(&keys::result(&task.id), &encode(&task.id, &record)?)?;
        let entry = keys::done(&task.command, &task.tenant_id, second, &task.id);
        batch.set(&entry, status.as_str().as_bytes())?;
        batch.delete(&keys::in_progress(&task.command, &task.tenant_id, &task.id))?;
        batch.set(&keys::task(&task.id), &encode(&task.id, &task)?)?;
        self.store.commit(batch).await?;
        Ok(record)
    }

    /// Takes the first hint of the highest priority that has one.
    fn next(&self, queue: &(String, String)) -> Option<(usize, Hint)> {
        let mut ready = self.ready();
        let lanes = ready.get_mut(queue)?;
        (0..PRIORITIES)
            .rev()
            .find_map(|p| lanes[p].pop_front().map(|hint| (p, hint)))
    }

    /// Leases the task of a hint, or returns none if the hint leads nowhere.
    async fn lease(
        &self,
        worker: &str,
        (command, tenant): &(String, String),
        priority: usize,
        hint: &Hint,
        lease: SignedDuration,
    ) -> Result<Option<Task>> {
        let _stripe = self.stripes.lock(&hint.id).await;
        let priority = u8::try_from(priority).unwrap_or_default();
        let entry = keys::pending(command, tenant, priority, hint.sequence, &hint.id);
        // The task of the hint may be gone, and another one may have its ID.
        if !self.store.has(&entry)? {
            return Ok(None);
        }
        let Some(mut task) = self
            .read(&hint.id)?
            .filter(|t| t.status == TaskStatus::Pending)
        else {
            let mut batch = Batch::new();
            batch.delete(&entry)?;
            self.store.commit(batch).await?;
            return Ok(None);
        };
        let now = self.now();
        task.status = TaskStatus::InProgress;
        task.last_known_location = Some(Location::InProgress);
        task.worker_id = worker.into();
        task.lease_until = WallTime::utc(whole_second(now.instant() + lease)).to_string();
        task.attempts += 1;
        (task.updated_at, task.claimed_at) = (now, Some(now));
        let mut batch = Batch::new();
        batch.delete(&entry)?;
        batch.set(&keys::in_progress(command, tenant, &task.id), b"")?;
        batch.set(&keys::task(&task.id), &encode(&task.id, &task)?)?;
        self.store.commit(batch).await?;
        // The log is not for the worker.
        task.attempt_log.clear();
        Ok(Some(task))
    }

    fn read(&self, id: &str) -> Result<Option<Task>> {
        let Some(body) = self.store.get(&keys::task(id))? else {
            return Ok(None);
        };
        serde_json::from_slice(&body)
            .map(Some)
            .map_err(|source| malformed(id, source))
    }

    fn now(&self) -> WallTime {
        WallTime::in_zone(Timestamp::now(), &self.zone)
    }

    fn ready(&self) -> MutexGuard<'_, HashMap<(String, String), Lanes>> {
        // Hints are added and taken one by one. A panic leaves none of them half done.
        self.ready.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

#[async_trait]
impl TaskStore for Tasks {
    async fn create(&self, new: NewTask) -> std::result::Result<Task, TaskError> {
        Ok(self.create_task(new).await?)
    }

    async fn claim(
        &self,
        worker: &str,
        tenant: &str,
        commands: &[String],
        lease: SignedDuration,
    ) -> std::result::Result<Option<Task>, TaskError> {
        Ok(self.claim_next(worker, tenant, commands, lease).await?)
    }

    async fn submit(&self, submission: Submission) -> std::result::Result<ResultRecord, TaskError> {
        Ok(self.finish(submission).await?)
    }
}

/// Rounds up, so that a lease never ends before its time.
fn whole_second(time: Timestamp) -> Timestamp {
    let second = time.as_second() + i64::from(time.subsec_nanosecond() > 0);
    Timestamp::from_second(second).unwrap_or(Timestamp::MAX)
}

fn encode(id: &str, value: &impl serde::Serialize) -> Result<Vec<u8>> {
    serde_json::to_vec(value).map_err(|source| malformed(id, source))
}

fn malformed(id: &str, source: serde_json::Error) -> StoreError {
    StoreError::Record {
        id: id.into(),
        source: Arc::new(source),
    }
}
