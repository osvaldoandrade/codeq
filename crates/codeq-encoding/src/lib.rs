//! Text forms that are stored or sent: canonical JSON, times and variable-length integers.

pub mod json;
mod time;

pub use time::{WallTime, WallTimeError};
