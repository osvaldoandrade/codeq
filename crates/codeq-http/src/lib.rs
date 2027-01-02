//! The HTTP API and the web console.

mod access;
mod answer;
mod tasks;

pub use access::{Access, Identity};

use std::sync::Arc;

use axum::Router;
use axum::routing::post;
use codeq_ports::TaskStore;

/// What the handlers share.
#[derive(Clone, Debug)]
struct Api {
    tasks: Arc<dyn TaskStore>,
    access: Arc<Access>,
}

/// Returns the routes of the API.
pub fn router(tasks: Arc<dyn TaskStore>, access: Access) -> Router {
    Router::new()
        .route("/v1/codeq/tasks", post(tasks::create))
        .route("/v1/codeq/tasks/claim", post(tasks::claim))
        .route("/v1/codeq/tasks/{id}/result", post(tasks::submit))
        .with_state(Api {
            tasks,
            access: Arc::new(access),
        })
}
