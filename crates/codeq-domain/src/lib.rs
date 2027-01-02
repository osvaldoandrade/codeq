//! The types that the API and the store share: tasks, results, error codes and names.

mod priority;
mod result;
mod task;

pub use priority::Priority;
pub use result::ResultRecord;
pub use task::{Attempt, Location, Task, TaskStatus};
