//! Decides when the commits of a store reach the disk.
//!
//! A commit that waits for no sync is in the log only in name. The engine keeps the end of the
//! log in the memory of the process until later commits fill a block, and a process that is
//! killed takes it along. So a store that does not sync each commit notes that it has unsynced
//! ones, and a thread syncs them.
//!
//! The first of them is synced at once. The next sync begins an interval later at the earliest,
//! or ten times what this one took if that is longer: the disk has the tables of the engine to
//! sync as well, and when they fall behind, the engine stops every write.

use std::fmt;
use std::sync::{Arc, Condvar, Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

use eben::WriteOptions;

use crate::batch::Batch;
use crate::error::{EngineError, Result};
use crate::handle::Handle;

/// How many times as long as a sync takes the time to the next one is at least.
const PERIOD_FACTOR: u32 = 10;

/// What a commit waits for before it returns.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Durability {
    /// The commit is on the disk.
    EachCommit,
    /// The commit is visible. Syncs begin at least this time after each other.
    Within(Duration),
}

/// Is told once that the log of a store is lost. It has to end the process: the store would
/// acknowledge writes that it cannot keep.
pub type OnLoss = Arc<dyn Fn(&EngineError) + Send + Sync>;

/// Commits to one store. A store has one writer, so that no unsynced commit goes unnoticed.
pub(crate) struct Writer {
    db: Arc<Handle>,
    durability: Durability,
    on_loss: OnLoss,
    state: Mutex<State>,
    /// Is told when the first unsynced commit appears, and when the writer closes.
    changed: Condvar,
}

#[derive(Default)]
struct State {
    /// Whether anything was committed since the last sync began. It is set after the commit and
    /// cleared before the sync: a commit whose mark was cleared is in the log by then.
    unsynced: bool,
    closing: bool,
    /// Why the log is lost.
    lost: Option<EngineError>,
}

impl fmt::Debug for Writer {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Writer")
            .field("durability", &self.durability)
            .finish_non_exhaustive()
    }
}

impl Writer {
    pub(crate) fn new(db: Arc<Handle>, durability: Durability, on_loss: OnLoss) -> Self {
        Self {
            db,
            durability,
            on_loss,
            state: Mutex::default(),
            changed: Condvar::new(),
        }
    }

    /// Commits a batch, and waits for the disk if each commit has to be on it. Refuses everything
    /// once the log is lost.
    pub(crate) fn commit(&self, batch: &mut Batch) -> Result<()> {
        if let Some(loss) = &self.lock().lost {
            return Err(loss.clone());
        }
        let is_durable = self.durability == Durability::EachCommit;
        let options = if is_durable {
            WriteOptions::SYNC
        } else {
            WriteOptions::NO_SYNC
        };
        let outcome = self.db.with(|db| db.apply(&mut batch.0, options)).map(drop);
        if !is_durable && !std::mem::replace(&mut self.lock().unsynced, true) {
            self.changed.notify_one();
        }
        outcome.inspect_err(|error| {
            if !error.is_refusal() {
                self.lose(error);
            }
        })
    }

    /// Writes everything committed so far to the disk, and returns how long the disk took. Any
    /// failure means that the log is lost: the engine cannot tell what of it has reached the disk.
    pub(crate) fn sync(&self) -> Result<Duration> {
        let mut state = self.lock();
        if let Some(loss) = &state.lost {
            return Err(loss.clone());
        }
        if !std::mem::take(&mut state.unsynced) {
            return Ok(Duration::ZERO);
        }
        drop(state);
        let took = self.db.with(|db| {
            // An empty record changes no key, and the engine syncs its log only for a write.
            let mut record = eben::Batch::new();
            record.log_data(&[])?;
            let pending = db.apply_no_sync_wait(&mut record)?;
            // The engine may have held the record back until its tables had caught up, for as long
            // as that takes. Only what comes now is the disk at work for the log.
            let began = Instant::now();
            pending.wait()?;
            Ok(began.elapsed())
        });
        took.inspect_err(|error| self.lose(error))
    }

    /// Syncs unsynced commits until the writer closes or a sync fails.
    pub(crate) fn run(&self, interval: Duration) {
        loop {
            let idle = |state: &mut State| !state.unsynced && !state.closing;
            let state = self.changed.wait_while(self.lock(), idle);
            if state.unwrap_or_else(PoisonError::into_inner).closing {
                return;
            }
            let Ok(took) = self.sync() else {
                return;
            };
            let pause = interval.max(took * PERIOD_FACTOR).saturating_sub(took);
            let open = |state: &mut State| !state.closing;
            // It ends early when the writer closes, which the next round sees.
            drop(self.changed.wait_timeout_while(self.lock(), pause, open));
        }
    }

    /// Ends [`run`](Self::run). What is unsynced stays so until the next [`sync`](Self::sync).
    pub(crate) fn close(&self) {
        self.lock().closing = true;
        self.changed.notify_all();
    }

    /// Takes no more commits, and tells the owner once that the log is lost.
    pub(crate) fn lose(&self, error: &EngineError) {
        let mut state = self.lock();
        let is_known = state.lost.is_some();
        state.lost.get_or_insert_with(|| error.clone());
        drop(state);
        if !is_known {
            (self.on_loss)(error);
        }
    }

    fn lock(&self) -> MutexGuard<'_, State> {
        // Each field is set on its own: a panic leaves nothing half done.
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }
}
