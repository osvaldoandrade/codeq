//! The thread that commits to a store.

use std::sync::{PoisonError, RwLock};

use tokio::sync::{mpsc, oneshot};

use crate::batch::Batch;
use crate::error::{EngineError, Result};
use crate::writer::Writer;

/// How many callers share one commit at most.
const MAX_MERGED: usize = 64;

/// How many callers wait for the thread before the next one waits to get in line.
const QUEUE: usize = 1024;

/// A batch, and who waits for its commit.
#[derive(Debug)]
pub(crate) struct Request {
    batch: Batch,
    done: oneshot::Sender<Result<()>>,
}

/// The way to the thread that commits.
#[derive(Debug)]
pub(crate) struct Commits(RwLock<Option<mpsc::Sender<Request>>>);

impl Commits {
    /// Returns the way to the thread, and what the thread reads.
    pub(crate) fn channel() -> (Self, mpsc::Receiver<Request>) {
        let (sender, receiver) = mpsc::channel(QUEUE);
        (Self(RwLock::new(Some(sender))), receiver)
    }

    /// Commits a batch together with what else waits.
    ///
    /// The commit happens even if the caller stops waiting. Whoever has to do something after it
    /// must not be dropped in between.
    pub(crate) async fn commit(&self, batch: Batch) -> Result<()> {
        // The lock guards only whether the way is open, so a panic leaves nothing half done.
        let sender = self
            .0
            .read()
            .unwrap_or_else(PoisonError::into_inner)
            .clone();
        let sender = sender.ok_or(EngineError::Closed)?;
        let (done, outcome) = oneshot::channel();
        // Without a receiver the thread has panicked, and takes nothing any more.
        sender
            .send(Request { batch, done })
            .await
            .map_err(|_| EngineError::Panicked)?;
        drop(sender);
        outcome.await.unwrap_or(Err(EngineError::Panicked))
    }

    /// Takes no more commits. The thread ends after those that are in line.
    pub(crate) fn close(&self) {
        self.0
            .write()
            .unwrap_or_else(PoisonError::into_inner)
            .take();
    }
}

/// Commits what arrives until the way is closed and the line is empty.
pub(crate) fn run(writer: &Writer, mut requests: mpsc::Receiver<Request>) {
    while let Some(Request {
        batch: mut merged,
        done,
    }) = requests.blocking_recv()
    {
        let mut waiting = vec![done];
        while waiting.len() < MAX_MERGED {
            let Ok(Request { batch, done }) = requests.try_recv() else {
                break;
            };
            match merged.append(&batch) {
                Ok(()) => waiting.push(done),
                Err(error) => {
                    // Only this caller is told. The others are committed without it.
                    done.send(Err(error)).ok();
                    break;
                }
            }
        }
        let outcome = writer.commit(&mut merged);
        for done in waiting {
            done.send(outcome.clone()).ok();
        }
    }
}
