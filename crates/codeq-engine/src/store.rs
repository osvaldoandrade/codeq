//! One store: a directory of the engine, with the thread that commits to it.

use std::fmt;
use std::path::Path;
use std::sync::{Arc, Mutex, PoisonError};
use std::thread::{Builder, JoinHandle};

use eben::{Database, DatabaseOptions, FormatMajorVersion, IterBounds, IterOptions};

use crate::batch::Batch;
use crate::commit::{self, Commits};
use crate::error::{EngineError, Result};
use crate::handle::Handle;
use crate::writer::{Durability, OnLoss, Writer};

/// The engine format of every store. It is part of the data format of codeQ. From this version
/// on, the engine can tell damage at the end of its log from a write that was interrupted.
const FORMAT: FormatMajorVersion = FormatMajorVersion::WalSyncChunks;

/// How a store is opened.
#[derive(Clone)]
pub struct StoreOptions {
    /// What a commit waits for.
    pub durability: Durability,
    /// Who ends the process when the log is lost.
    pub on_loss: OnLoss,
    /// The size of the cache for blocks, in bytes.
    pub cache_size: usize,
}

impl fmt::Debug for StoreOptions {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("StoreOptions")
            .field("durability", &self.durability)
            .field("cache_size", &self.cache_size)
            .finish_non_exhaustive()
    }
}

/// A key and its value.
pub type Entry = (Vec<u8>, Vec<u8>);

/// An open store.
pub struct Store {
    db: Arc<Handle>,
    commits: Commits,
    writer: Arc<Writer>,
    /// The thread that commits and the one that syncs, until the store closes.
    threads: Mutex<Vec<JoinHandle<()>>>,
}

impl fmt::Debug for Store {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Store")
            .field("writer", &self.writer)
            .finish_non_exhaustive()
    }
}

impl Store {
    /// Opens the store in `dir`, or creates it.
    pub fn open(dir: impl AsRef<Path>, options: &StoreOptions) -> Result<Self> {
        Self::open_with(dir.as_ref(), options, engine_options(options))
    }

    fn open_with(dir: &Path, options: &StoreOptions, engine: DatabaseOptions) -> Result<Self> {
        let db = Arc::new(Handle::new(Database::open(dir, engine)?));
        let writer = Arc::new(Writer::new(
            Arc::clone(&db),
            options.durability,
            Arc::clone(&options.on_loss),
        ));
        let (commits, requests) = Commits::channel();
        let mut threads = vec![spawn("codeq-commit", {
            let writer = Arc::clone(&writer);
            move || commit::run(&writer, requests)
        })?];
        if let Durability::Within(interval) = options.durability {
            let writer = Arc::clone(&writer);
            threads.push(spawn("codeq-sync", move || writer.run(interval))?);
        }
        Ok(Self {
            db,
            commits,
            writer,
            threads: Mutex::new(threads),
        })
    }

    /// Returns the value of a key.
    pub fn get(&self, key: &[u8]) -> Result<Option<Vec<u8>>> {
        self.db
            .with(|db| Ok(db.get(key)?.map(|value| value.to_vec())))
    }

    /// Whether there is a value for a key.
    pub fn has(&self, key: &[u8]) -> Result<bool> {
        self.db.with(|db| Ok(db.get(key)?.is_some()))
    }

    /// Returns the entries from `start` to before `end`, in the order of their keys.
    pub fn entries(&self, start: &[u8], end: &[u8]) -> Result<Vec<Entry>> {
        let bounds = IterBounds::new(Some(start), Some(end));
        let options = IterOptions {
            bounds,
            ..IterOptions::default()
        };
        let mut iter = self.db.with(|db| db.iter(options))?;
        let mut found = Vec::new();
        let mut is_valid = iter.first()?;
        while is_valid {
            found.push((iter.key().to_vec(), iter.value()?.to_vec()));
            is_valid = iter.next()?;
        }
        Ok(found)
    }

    /// Writes a batch, and returns when it is visible and as durable as the store makes it.
    ///
    /// The write happens even if the caller stops waiting. Whoever has to do something after it
    /// must not be dropped in between.
    pub async fn commit(&self, batch: Batch) -> Result<()> {
        self.commits.commit(batch).await
    }

    /// Commits what is in line, writes it to the disk, and closes the store. Later operations
    /// fail with [`EngineError::Closed`]. Blocks until the engine has come to rest.
    pub fn close(&self) -> Result<()> {
        self.commits.close();
        self.writer.close();
        // Held until the end, so that a second caller returns no sooner than the first.
        let mut threads = self.threads.lock().unwrap_or_else(PoisonError::into_inner);
        let ended = threads
            .drain(..)
            .map(JoinHandle::join)
            .filter(std::result::Result::is_err);
        let panicked = ended.count() > 0;
        let synced = self.writer.sync();
        let closed = self.db.close();
        if panicked {
            Err(EngineError::Panicked)
        } else {
            synced.and(closed)
        }
    }
}

fn engine_options(options: &StoreOptions) -> DatabaseOptions {
    DatabaseOptions {
        format_major_version: FORMAT,
        cache_size: options.cache_size,
        mem_table_size: 64 << 20,
        l0_stop_writes_threshold: 64,
        ..DatabaseOptions::default()
    }
}

fn spawn(name: &str, work: impl FnOnce() + Send + 'static) -> Result<JoinHandle<()>> {
    Builder::new()
        .name(name.into())
        .spawn(work)
        .map_err(|source| EngineError::Io {
            doing: "start a thread",
            source: Arc::new(source),
        })
}

#[cfg(test)]
mod tests;
