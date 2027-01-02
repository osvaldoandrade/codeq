//! The store of the tasks.

use std::error::Error;
use std::fmt::Debug;
use std::sync::Arc;

use async_trait::async_trait;
use codeq_domain::{Priority, ResultRecord, Task, TaskStatus};
use jiff::SignedDuration;
use serde_json::value::RawValue;

/// Why the store did not do what it was asked.
#[derive(Clone, Debug, thiserror::Error)]
pub enum TaskError {
    /// There is no such task for this tenant.
    #[error("no such task")]
    NotFound,
    /// No worker holds the task.
    #[error("this task is not in progress")]
    NotInProgress,
    /// Another worker holds the task.
    #[error("another worker holds this task")]
    NotLeaseOwner,
    /// The server failed, and the caller can do nothing about it.
    #[error("the store failed: {0}")]
    Failed(Arc<dyn Error + Send + Sync>),
}

/// What a new task is made of.
#[derive(Clone, Debug)]
pub struct NewTask {
    /// The command.
    pub command: String,
    /// The canonical payload.
    pub payload: String,
    /// The priority.
    pub priority: Priority,
    /// How often the task is delivered at most.
    pub max_attempts: u32,
    /// The tenant.
    pub tenant: String,
}

/// The result of a worker.
#[derive(Clone, Debug)]
pub struct Submission {
    /// The task.
    pub id: String,
    /// The worker.
    pub worker: String,
    /// The tenant of the worker.
    pub tenant: String,
    /// How the task ends.
    pub status: TaskStatus,
    /// What the worker returns.
    pub result: Option<Box<RawValue>>,
    /// Why it failed.
    pub error: String,
}

/// Creates, claims and finishes tasks.
///
/// A change has to run to its end once it has begun: what follows a commit would be lost
/// otherwise. Callers run each in a task of its own, and do not drop it.
#[async_trait]
pub trait TaskStore: Debug + Send + Sync {
    /// Stores a new task and makes it ready.
    async fn create(&self, new: NewTask) -> Result<Task, TaskError>;

    /// Leases the next ready task of the commands to a worker. A lease that would end after the
    /// calendar does, ends with it.
    async fn claim(
        &self,
        worker: &str,
        tenant: &str,
        commands: &[String],
        lease: SignedDuration,
    ) -> Result<Option<Task>, TaskError>;

    /// Ends a task with the result of the worker that holds it.
    async fn submit(&self, submission: Submission) -> Result<ResultRecord, TaskError>;
}
