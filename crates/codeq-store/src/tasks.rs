//! Creates, claims and finishes tasks.

use std::collections::{HashMap, VecDeque};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};

use async_trait::async_trait;
use codeq_domain::{Attempt, Location, Priority, ResultRecord, Task, TaskStatus};
use codeq_encoding::WallTime;
use codeq_engine::{Batch, Store};
use codeq_keys as keys;
use codeq_ports::{NewTask, Submission, TaskError, TaskStore};
use jiff::tz::TimeZone;
use jiff::{SignedDuration, Timestamp};
use uuid::Uuid;

use crate::error::{Result, StoreError};
use crate::stripes::Stripes;

/// A place in a queue that may lead to a ready task.
#[derive(Debug, Default)]
struct Hint {
    sequence: u64,
    id: String,
}

/// A command in lower case, and a tenant.
type Queue = (String, String);

/// The hints of a queue, by priority.
#[derive(Debug, Default)]
struct Lanes([VecDeque<Hint>; Priority::COUNT]);

impl Lanes {
    fn of(&mut self, priority: Priority) -> &mut VecDeque<Hint> {
        &mut self.0[usize::from(priority.get())]
    }

    /// Takes the first hint of the highest priority that has one.
    fn pop(&mut self) -> Option<(Priority, Hint)> {
        Priority::from_the_highest().find_map(|p| Some((p, self.of(p).pop_front()?)))
    }
}

/// A hint that a claim has taken from its queue. Nobody looks for the task in the store while
/// the server runs, so the hint goes back to the front unless the claim has found out where it
/// leads: after an error, after a panic, and when nobody waits for the claim any more.
#[derive(Debug)]
struct Taken<'a> {
    tasks: &'a Tasks,
    queue: &'a Queue,
    priority: Priority,
    hint: Hint,
    is_spent: bool,
}

impl Taken<'_> {
    fn spend(mut self) {
        self.is_spent = true;
    }
}

impl Drop for Taken<'_> {
    fn drop(&mut self) {
        if !self.is_spent {
            let hint = std::mem::take(&mut self.hint);
            let mut ready = self.tasks.ready();
            let lanes = ready.entry(self.queue.clone()).or_default();
            lanes.of(self.priority).push_front(hint);
        }
    }
}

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
    ready: Mutex<HashMap<Queue, Lanes>>,
    zone: TimeZone,
}

impl Tasks {
    /// Reads from the store which tasks are ready.
    pub fn open(store: Arc<Store>, zone: TimeZone) -> Result<Self> {
        let mut ready: HashMap<Queue, Lanes> = HashMap::new();
        let mut last = 0;
        let (start, end) = keys::all_queues();
        for (key, _) in store.entries(&start, &end)? {
            let Some(entry) = keys::read_pending(&key) else {
                continue;
            };
            last = last.max(entry.sequence);
            let Some(priority) = Priority::new(entry.priority) else {
                continue;
            };
            let lanes = ready.entry((entry.command, entry.tenant)).or_default();
            lanes.of(priority).push_back(Hint {
                sequence: entry.sequence,
                id: entry.id,
            });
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
            priority: u32::from(new.priority.get()),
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
            new.priority.get(),
            sequence,
            &task.id,
        );
        batch.set(&entry, b"")?;
        self.store.commit(batch).await?;
        let queue = (task.command.to_lowercase(), task.tenant_id.clone());
        let id = task.id.clone();
        let mut ready = self.ready();
        let lanes = ready.entry(queue).or_default();
        lanes.of(new.priority).push_back(Hint { sequence, id });
        drop(ready);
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
            while let Some(taken) = self.take(&queue) {
                let task = self.lease(worker, &taken, lease).await?;
                taken.spend();
                if task.is_some() {
                    return Ok(task);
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

    /// Takes the hint that comes next in a queue.
    fn take<'a>(&'a self, queue: &'a Queue) -> Option<Taken<'a>> {
        let (priority, hint) = self.ready().get_mut(queue)?.pop()?;
        let tasks = self;
        Some(Taken {
            tasks,
            queue,
            priority,
            hint,
            is_spent: false,
        })
    }

    /// Leases the task of a hint, or returns none if the hint leads nowhere.
    async fn lease(
        &self,
        worker: &str,
        taken: &Taken<'_>,
        lease: SignedDuration,
    ) -> Result<Option<Task>> {
        let Hint { sequence, id } = &taken.hint;
        let (command, tenant) = taken.queue;
        let _stripe = self.stripes.lock(id).await;
        let entry = keys::pending(command, tenant, taken.priority.get(), *sequence, id);
        // The task of the hint may be gone, and another one may have its ID.
        if !self.store.has(&entry)? {
            return Ok(None);
        }
        let Some(mut task) = self.claimable(id, taken.queue)? else {
            let mut batch = Batch::new();
            batch.delete(&entry)?;
            self.store.commit(batch).await?;
            return Ok(None);
        };
        let now = self.now();
        let end = now.instant().saturating_add(lease);
        let end = whole_second(end.unwrap_or(Timestamp::MAX));
        task.status = TaskStatus::InProgress;
        task.last_known_location = Some(Location::InProgress);
        task.worker_id = worker.into();
        task.lease_until = WallTime::utc(end).to_string();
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

    /// Returns the task behind a ready entry of a queue, or none if the entry is stale. An entry
    /// whose task cannot be decoded is stale too: it would fail every claim of its queue.
    fn claimable(&self, id: &str, (command, tenant): &Queue) -> Result<Option<Task>> {
        let task = match self.read(id) {
            Err(StoreError::Record { .. }) => None,
            read => read?,
        };
        Ok(task.filter(|task| {
            task.status == TaskStatus::Pending
                && task.command.to_lowercase() == *command
                && task.tenant_id == *tenant
        }))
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

#[cfg(test)]
mod tests;
