//! The stores of a data directory. The only crate that knows the storage engine.
//!
//! A [`Store`] is one directory of the engine. Whoever writes to it hands a [`Batch`] to
//! [`Store::commit`]: one thread for each store merges what waits and commits it at once.
//! When the log of a store cannot be written any more, every later write would be lost, so the
//! owner is told through [`OnLoss`] and has to end the process.

mod batch;
mod commit;
mod error;
mod handle;
mod store;
mod writer;

pub use batch::Batch;
pub use error::{EngineError, Result};
pub use store::{Entry, Store, StoreOptions};
pub use writer::{Durability, OnLoss};
