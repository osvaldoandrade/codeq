//! Decides when the commits of a store reach the disk.
//!
//! A commit that waits for no sync is in the log only in name. The engine keeps the end of the
//! log in the memory of the process until later commits fill a block, and a process that is
//! killed takes it along. So a store that does not sync each commit notes that it has unsynced
//! ones, and a thread syncs them after a short while.

use std::fmt;
use std::sync::{Arc, Condvar, Mutex, MutexGuard, PoisonError};
use std::time::Duration;

use eben::{Database, WriteOptions};

use crate::batch::Batch;
use crate::error::{EngineError, Result};
use crate::handle::Handle;

/// What a commit waits for before it returns.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Durability {
    /// The commit is on the disk.
    EachCommit,
    /// The commit is visible. It is on the disk after about this time.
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

    /// Commits a batch, and waits for the disk if each commit has to be on it.
    pub(crate) fn commit(&self, batch: &mut Batch) -> Result<()> {
        if self.durability == Durability::EachCommit {
            return self.checked(|db| db.apply(&mut batch.0, WriteOptions::SYNC));
        }
        let outcome = self.checked(|db| db.apply(&mut batch.0, WriteOptions::NO_SYNC));
        if !std::mem::replace(&mut self.lock().unsynced, true) {
            self.changed.notify_one();
        }
        outcome
    }

    /// Writes everything committed so far to the disk.
    pub(crate) fn sync(&self) -> Result<()> {
        if !std::mem::take(&mut self.lock().unsynced) {
            return Ok(());
        }
        // An empty record changes no key, and the engine syncs its log only for a write.
        self.checked(|db| db.log_data(&[], WriteOptions::SYNC))
    }

    /// Syncs unsynced commits after `interval` each, until the writer closes or a sync fails.
    pub(crate) fn run(&self, interval: Duration) {
        loop {
            let idle = |state: &mut State| !state.unsynced && !state.closing;
            let state = self.changed.wait_while(self.lock(), idle);
            let open = |state: &mut State| !state.closing;
            let state = state.unwrap_or_else(PoisonError::into_inner);
            let waited = self.changed.wait_timeout_while(state, interval, open);
            if waited.unwrap_or_else(PoisonError::into_inner).0.closing || self.sync().is_err() {
                return;
            }
        }
    }

    /// Ends [`run`](Self::run). What is unsynced stays so until the next [`sync`](Self::sync).
    pub(crate) fn close(&self) {
        self.lock().closing = true;
        self.changed.notify_all();
    }

    /// Writes to the database, and tells the owner if that shows that the log is lost.
    fn checked<T>(&self, write: impl FnOnce(&Database) -> eben::Result<T>) -> Result<()> {
        let outcome = self.db.with(write).map(drop);
        if let Err(error) = &outcome
            && error.is_loss()
        {
            (self.on_loss)(error);
        }
        outcome
    }

    fn lock(&self) -> MutexGuard<'_, State> {
        // Two flags that are set on their own: a panic leaves nothing half done.
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }
}
