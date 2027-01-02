//! The outcome of a task.

use codeq_encoding::WallTime;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use crate::TaskStatus;

/// The stored outcome of a task.
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ResultRecord {
    /// The task.
    pub task_id: String,
    /// How it ended.
    pub status: TaskStatus,
    /// What the worker returned. Its numbers are as the worker wrote them.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub result: Option<Box<RawValue>>,
    /// Why it failed.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub error: String,
    /// When it ended.
    pub completed_at: WallTime,
}
