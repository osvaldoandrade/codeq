//! Why an operation on a store failed.

use std::sync::Arc;

/// The result of an operation on a store.
pub type Result<T> = std::result::Result<T, EngineError>;

/// Why an operation on a store failed. All who shared a commit get a copy of its error.
#[derive(Clone, Debug, thiserror::Error)]
pub enum EngineError {
    /// The store was closed, or begins to close. The write is not stored.
    #[error("store is closed")]
    Closed,
    /// A thread of the store has panicked, and commits may be missing.
    #[error("a thread of the store has panicked")]
    Panicked,
    /// The directory was written in a format that this build does not read.
    #[error("the store has another data format, and nothing is converted: {0}")]
    UnsupportedFormat(Arc<eben::Error>),
    /// The storage engine refused or failed.
    #[error("storage engine: {0}")]
    Storage(Arc<eben::Error>),
    /// The operating system refused something around the store.
    #[error("{doing}: {source}")]
    Io {
        /// What was being done.
        doing: &'static str,
        /// The error of the operating system.
        source: Arc<std::io::Error>,
    },
}

impl EngineError {
    /// Whether the log of the store is lost, so that no later write can become durable.
    pub(crate) fn is_loss(&self) -> bool {
        matches!(self, Self::Storage(error)
            if matches!(error.kind(), eben::ErrorKind::Background | eben::ErrorKind::Io))
    }
}

impl From<eben::Error> for EngineError {
    fn from(error: eben::Error) -> Self {
        match error.kind() {
            eben::ErrorKind::Closed => Self::Closed,
            eben::ErrorKind::UnsupportedFormat => Self::UnsupportedFormat(Arc::new(error)),
            _ => Self::Storage(Arc::new(error)),
        }
    }
}
