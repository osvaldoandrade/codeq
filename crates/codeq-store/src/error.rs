//! Why an operation on the store failed.

use std::sync::Arc;

use codeq_engine::EngineError;
use codeq_ports::TaskError;

/// The result of an operation on the store.
pub(crate) type Result<T> = std::result::Result<T, StoreError>;

/// Why an operation on the store failed.
#[derive(Clone, Debug, thiserror::Error)]
pub enum StoreError {
    /// The caller may not do it.
    #[error(transparent)]
    Refused(#[from] TaskError),
    /// A stored record cannot be read, or one cannot be written.
    #[error("record of {id}: {source}")]
    Record {
        /// The task.
        id: String,
        /// What is wrong with it.
        source: Arc<serde_json::Error>,
    },
    /// The engine failed.
    #[error(transparent)]
    Engine(#[from] EngineError),
}

impl From<StoreError> for TaskError {
    fn from(error: StoreError) -> Self {
        match error {
            StoreError::Refused(refusal) => refusal,
            failure => Self::Failed(Arc::new(failure)),
        }
    }
}
