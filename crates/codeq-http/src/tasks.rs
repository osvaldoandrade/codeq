//! `/v1/codeq/tasks`

use std::borrow::Cow;

use axum::extract::{Path, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use bytes::Bytes;
use codeq_domain::{Priority, TaskStatus};
use codeq_encoding::json;
use codeq_ports::{NewTask, Submission};
use jiff::SignedDuration;
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::Api;
use crate::answer::{Refusal, with_json};

const DEFAULT_LEASE_SECONDS: i64 = 300;
const MAX_LEASE_SECONDS: i64 = 12 * 60 * 60;
const DEFAULT_MAX_ATTEMPTS: u32 = 5;

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Create<'a> {
    command: String,
    #[serde(borrow)]
    payload: &'a RawValue,
    #[serde(default)]
    priority: i64,
    #[serde(default)]
    max_attempts: u32,
}

pub(crate) async fn create(
    State(api): State<Api>,
    headers: HeaderMap,
    body: Bytes,
) -> Result<Response, Refusal> {
    let producer = api.access.producer(&headers)?;
    let request: Create<'_> = read(&body)?;
    let payload = json::canonical(request.payload.get())
        .map_err(|_| Refusal::Invalid("invalid 'payload' (must be a JSON value)".into()))?;
    let new = NewTask {
        command: request.command,
        payload,
        priority: Priority::nearest(request.priority),
        max_attempts: match request.max_attempts {
            0 => DEFAULT_MAX_ATTEMPTS,
            n => n,
        },
        tenant: producer.tenant.clone(),
    };
    let tasks = api.tasks;
    let task = to_its_end(async move { tasks.create(new).await }).await??;
    Ok(with_json(StatusCode::ACCEPTED, &task))
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Claim {
    #[serde(default)]
    commands: Vec<String>,
    #[serde(default)]
    lease_seconds: i64,
}

pub(crate) async fn claim(
    State(api): State<Api>,
    headers: HeaderMap,
    body: Bytes,
) -> Result<Response, Refusal> {
    let worker = api.access.worker(&headers)?.clone();
    let request: Claim = read(&body)?;
    let lease = SignedDuration::from_secs(match request.lease_seconds {
        ..=0 => DEFAULT_LEASE_SECONDS,
        seconds @ ..=MAX_LEASE_SECONDS => seconds,
        seconds => {
            let limit = format!("over the limit of {MAX_LEASE_SECONDS} (limits.maxLeaseSeconds)");
            let message = format!("'leaseSeconds' is {seconds}, {limit}");
            return Err(Refusal::Invalid(message.into()));
        }
    });
    let tasks = api.tasks;
    let claimed = to_its_end(async move {
        tasks
            .claim(&worker.subject, &worker.tenant, &request.commands, lease)
            .await
    });
    Ok(match claimed.await?? {
        Some(task) => with_json(StatusCode::OK, &task),
        None => StatusCode::NO_CONTENT.into_response(),
    })
}

#[derive(Deserialize)]
struct Outcome<'a> {
    status: TaskStatus,
    #[serde(borrow, default)]
    result: Option<&'a RawValue>,
    #[serde(default)]
    error: String,
}

pub(crate) async fn submit(
    State(api): State<Api>,
    Path(id): Path<String>,
    headers: HeaderMap,
    body: Bytes,
) -> Result<Response, Refusal> {
    let worker = api.access.worker(&headers)?.clone();
    let Outcome {
        status,
        result,
        error,
    } = read(&body)?;
    let result = result.map(stored_result).transpose()?;
    if !matches!(
        status,
        TaskStatus::Completed | TaskStatus::Failed | TaskStatus::Cancelled
    ) {
        return Err(Refusal::Invalid(
            "invalid 'status' (use COMPLETED, FAILED or CANCELLED)".into(),
        ));
    }
    let (worker, tenant) = (worker.subject, worker.tenant);
    let submission = Submission {
        id,
        worker,
        tenant,
        status,
        result,
        error,
    };
    let tasks = api.tasks;
    let record = to_its_end(async move { tasks.submit(submission).await }).await??;
    Ok(with_json(StatusCode::OK, &record))
}

/// Returns the result of a worker as it is stored: an object in canonical form.
fn stored_result(given: &RawValue) -> Result<Box<RawValue>, Refusal> {
    const INVALID: Refusal =
        Refusal::Invalid(Cow::Borrowed("invalid body: 'result' must be an object"));
    if !given.get().starts_with('{') {
        return Err(INVALID);
    }
    let canonical = json::canonical(given.get()).map_err(|_| INVALID)?;
    RawValue::from_string(canonical).map_err(|_| INVALID)
}

/// Runs a change in a task of its own. The future of a handler is dropped when its client goes
/// away, and a change must not stop between its commit and what follows.
async fn to_its_end<T: Send + 'static>(
    change: impl Future<Output = T> + Send + 'static,
) -> Result<T, Refusal> {
    tokio::spawn(change).await.map_err(|_| Refusal::Lost)
}

fn read<'a, T: Deserialize<'a>>(body: &'a Bytes) -> Result<T, Refusal> {
    serde_json::from_slice(body).map_err(|_| Refusal::Invalid("invalid request body".into()))
}
