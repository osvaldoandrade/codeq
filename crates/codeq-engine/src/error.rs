//! Why an operation on a store failed.

use std::sync::Arc;

use eben::ErrorKind;

/// The result of an operation on a store.
pub type Result<T> = std::result::Result<T, EngineError>;

/// Why an operation on a store failed. All who shared a commit get a copy of its error.
#[derive(Clone, Debug, thiserror::Error)]
pub enum EngineError {
    /// The store was closed, or begins to close. The write is not stored.
    #[error("store is closed")]
    Closed,
    /// A thread of the store has panicked. Nobody knows whether the write is stored.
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
    /// Whether a commit that failed with this error was refused for what it is, so that the log
    /// of the store is as good as before. After any other error it is lost.
    pub(crate) fn is_refusal(&self) -> bool {
        match self {
            Self::Closed => true,
            Self::Storage(error) => match error.kind() {
                ErrorKind::InvalidArgument | ErrorKind::InvalidBatch => true,
                // A batch that is too large. With an error of the system below it, the disk is full.
                ErrorKind::ResourceExhausted => error.io_kind().is_none(),
                _ => false,
            },
            _ => false,
        }
    }
}

impl From<eben::Error> for EngineError {
    fn from(error: eben::Error) -> Self {
        match error.kind() {
            ErrorKind::Closed => Self::Closed,
            ErrorKind::UnsupportedFormat => Self::UnsupportedFormat(Arc::new(error)),
            _ => Self::Storage(Arc::new(error)),
        }
    }
}
