//! The database of a store, which can be closed while others still know the store.

use std::sync::{PoisonError, RwLock};

use eben::Database;

use crate::error::{EngineError, Result};

/// A database until it is closed.
#[derive(Debug)]
pub(crate) struct Handle(RwLock<Option<Database>>);

impl Handle {
    pub(crate) const fn new(db: Database) -> Self {
        Self(RwLock::new(Some(db)))
    }

    /// Uses the database, unless it is closed.
    pub(crate) fn with<T>(&self, work: impl FnOnce(&Database) -> eben::Result<T>) -> Result<T> {
        // The lock guards only whether the database is there. It guards itself against panics.
        let open = self.0.read().unwrap_or_else(PoisonError::into_inner);
        Ok(work(open.as_ref().ok_or(EngineError::Closed)?)?)
    }

    /// Waits for whoever uses the database, and closes it. Does nothing the second time.
    pub(crate) fn close(&self) -> Result<()> {
        let db = self
            .0
            .write()
            .unwrap_or_else(PoisonError::into_inner)
            .take();
        Ok(db.map_or(Ok(()), Database::close)?)
    }
}
