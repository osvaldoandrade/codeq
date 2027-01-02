//! The thread that commits to a store.

use tokio::sync::{mpsc, oneshot};

use crate::batch::Batch;
use crate::error::{EngineError, Result};
use crate::writer::Writer;

/// How many callers share one commit at most.
const MAX_MERGED: usize = 64;

/// How many callers wait for the thread before the next one waits to get in line.
const QUEUE: usize = 1024;

/// What the thread is asked to do.
#[derive(Debug)]
pub(crate) enum Request {
    /// Commit a batch, and tell who waits for it.
    Commit(Batch, oneshot::Sender<Result<()>>),
    /// Take no more requests, and end after those that are in line.
    Close,
}

/// The way to the thread that commits.
#[derive(Clone, Debug)]
pub(crate) struct Commits(mpsc::Sender<Request>);

impl Commits {
    /// Returns the way to the thread, and what the thread reads.
    pub(crate) fn channel() -> (Self, mpsc::Receiver<Request>) {
        let (sender, receiver) = mpsc::channel(QUEUE);
        (Self(sender), receiver)
    }

    /// Commits a batch together with what else waits.
    ///
    /// The commit happens even if the caller stops waiting. Whoever has to do something after it
    /// must not be dropped in between.
    pub(crate) async fn commit(&self, batch: Batch) -> Result<()> {
        let (done, outcome) = oneshot::channel();
        let request = Request::Commit(batch, done);
        self.0
            .send(request)
            .await
            .map_err(|_| EngineError::Closed)?;
        outcome.await.unwrap_or(Err(EngineError::Closed))
    }

    /// Ends the thread once it has committed what is in line. Blocks while the line is full.
    pub(crate) fn close(&self) {
        // Without a receiver the thread has ended already.
        self.0.blocking_send(Request::Close).ok();
    }
}

/// Commits what arrives until it is told to close.
pub(crate) fn run(writer: &Writer, mut requests: mpsc::Receiver<Request>) {
    while let Some(request) = requests.blocking_recv() {
        let Request::Commit(mut merged, done) = request else {
            requests.close();
            continue;
        };
        let mut waiting = vec![done];
        while waiting.len() < MAX_MERGED {
            match requests.try_recv() {
                Ok(Request::Commit(batch, done)) => match merged.append(&batch) {
                    Ok(()) => waiting.push(done),
                    Err(error) => {
                        // Only this caller is told. The others are committed without it.
                        done.send(Err(error)).ok();
                        break;
                    }
                },
                Ok(Request::Close) => requests.close(),
                Err(_) => break,
            }
        }
        let outcome = writer.commit(&mut merged);
        for done in waiting {
            done.send(outcome.clone()).ok();
        }
    }
}
