//! A task, as the API shows it and the store keeps it.

use std::collections::BTreeMap;

use codeq_encoding::WallTime;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

/// How far a task has come.
///
/// A task is pending until a worker claims it, and in progress while the worker holds its lease.
/// It ends completed with a result, or failed, with a result that says so or after its last
/// delivery, or cancelled.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "SCREAMING_SNAKE_CASE")]
pub enum TaskStatus {
    /// Waits for a worker.
    Pending,
    /// A worker holds the lease.
    InProgress,
    /// Ended with a result.
    Completed,
    /// Ended without one, and waits in the dead-letter queue.
    Failed,
    /// Somebody withdrew it.
    Cancelled,
}

impl TaskStatus {
    /// Returns the name in the API.
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Pending => "PENDING",
            Self::InProgress => "IN_PROGRESS",
            Self::Completed => "COMPLETED",
            Self::Failed => "FAILED",
            Self::Cancelled => "CANCELLED",
        }
    }
}

/// Where a task was written to last. A hint, and not authoritative.
///
/// The names are those of the structures of the first store. They are part of the stored task.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum Location {
    /// Among the ready tasks.
    #[serde(rename = "PENDING_LIST")]
    Pending,
    /// Among the delayed tasks.
    #[serde(rename = "DELAYED_ZSET")]
    Delayed,
    /// Among the tasks in progress.
    #[serde(rename = "INPROG_SET")]
    InProgress,
    /// In the dead-letter queue.
    #[serde(rename = "DLQ_SET")]
    DeadLetter,
    /// In no queue.
    #[serde(rename = "NONE")]
    Nowhere,
}

/// A delivery that ended.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Attempt {
    /// The number of the delivery.
    pub n: u32,
    /// Who had the task.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub worker_id: String,
    /// When the worker got it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claimed_at: Option<WallTime>,
    /// When the delivery ended.
    pub ended_at: WallTime,
    /// How it ended.
    pub outcome: String,
    /// What the worker said, or why the server ended it.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error: String,
}

/// One unit of work: what to run, how urgently, who holds it, and how it has fared so far.
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Task {
    /// The ID.
    pub id: String,
    /// The kind of work. It selects the queue.
    pub command: String,
    /// The payload, one JSON value as text.
    pub payload: String,
    /// The priority, 0 to 9. The highest goes first.
    #[serde(default, skip_serializing_if = "is_zero")]
    pub priority: u32,
    /// Who hears how the task ended.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub webhook: String,
    /// What the producer says about the task next to its payload.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub metadata: BTreeMap<String, String>,
    /// How far the task has come.
    pub status: TaskStatus,
    /// Where it was written to last.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_known_location: Option<Location>,
    /// Who holds it.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub worker_id: String,
    /// The end of the lease in UTC.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub lease_until: String,
    /// When the worker that holds the task claimed it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claimed_at: Option<WallTime>,
    /// How many times the task was delivered.
    #[serde(default, skip_serializing_if = "is_zero")]
    pub attempts: u32,
    /// How many times it is delivered at most.
    #[serde(default, skip_serializing_if = "is_zero")]
    pub max_attempts: u32,
    /// Why it ended without a result.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error: String,
    /// Says that there is a result.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub result_key: String,
    /// The tenant.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub tenant_id: String,
    /// When the task was created.
    pub created_at: WallTime,
    /// When it changed last.
    pub updated_at: WallTime,
    /// When it ended.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub finished_at: Option<WallTime>,
    /// The last JSON value that a worker reported.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub progress: Option<Box<RawValue>>,
    /// The last attempts that ended, the oldest first.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub attempt_log: Vec<Attempt>,
}

#[expect(
    clippy::trivially_copy_pass_by_ref,
    reason = "serde passes a reference"
)]
const fn is_zero(n: &u32) -> bool {
    *n == 0
}
