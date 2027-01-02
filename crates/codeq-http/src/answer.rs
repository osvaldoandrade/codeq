//! Answers of the API.

use std::borrow::Cow;

use axum::http::StatusCode;
use axum::http::header::CONTENT_TYPE;
use axum::response::{IntoResponse, Response};
use codeq_encoding::json;
use codeq_ports::TaskError;
use serde::Serialize;

/// Why a request is not served.
#[derive(Clone, Debug)]
pub(crate) enum Refusal {
    Unauthorized,
    Invalid(Cow<'static, str>),
    Task(TaskError),
    /// The task that served the request was lost.
    Lost,
}

impl From<TaskError> for Refusal {
    fn from(error: TaskError) -> Self {
        Self::Task(error)
    }
}

#[derive(Serialize)]
struct Problem<'a> {
    error: &'a str,
    message: &'a str,
}

impl IntoResponse for Refusal {
    fn into_response(self) -> Response {
        let (status, error, message) = match &self {
            Self::Unauthorized => (StatusCode::UNAUTHORIZED, "unauthorized", "unauthorized"),
            Self::Invalid(message) => (StatusCode::BAD_REQUEST, "invalid_request", &**message),
            Self::Task(TaskError::NotFound) => {
                (StatusCode::NOT_FOUND, "task_not_found", "no such task")
            }
            Self::Task(TaskError::NotInProgress) => (
                StatusCode::CONFLICT,
                "task_not_in_progress",
                "this task is not in progress",
            ),
            Self::Task(TaskError::NotLeaseOwner) => (
                StatusCode::FORBIDDEN,
                "not_lease_owner",
                "another worker holds this task",
            ),
            Self::Task(TaskError::Failed(_)) | Self::Lost => (
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal",
                "internal error",
            ),
        };
        with_json(status, &Problem { error, message })
    }
}

/// Answers with a value as JSON.
pub(crate) fn with_json(status: StatusCode, value: &impl Serialize) -> Response {
    match json::to_html_safe(value) {
        Ok(body) => (
            status,
            [(CONTENT_TYPE, "application/json; charset=utf-8")],
            body,
        )
            .into_response(),
        Err(_) => StatusCode::INTERNAL_SERVER_ERROR.into_response(),
    }
}
