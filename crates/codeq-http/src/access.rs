//! Who may call the API.

use axum::http::HeaderMap;
use axum::http::header::AUTHORIZATION;

use crate::answer::Refusal;

/// Whom a token stands for.
#[derive(Clone, Debug)]
pub struct Identity {
    /// The producer or worker.
    pub subject: String,
    /// Its tenant.
    pub tenant: String,
}

/// The tokens that the server accepts.
#[derive(Clone, Debug)]
pub struct Access {
    /// The token of the producer, and who it is.
    pub producer: (String, Identity),
    /// The token of the worker, and who it is.
    pub worker: (String, Identity),
}

impl Access {
    pub(crate) fn producer(&self, headers: &HeaderMap) -> Result<&Identity, Refusal> {
        allowed(&self.producer, headers)
    }

    pub(crate) fn worker(&self, headers: &HeaderMap) -> Result<&Identity, Refusal> {
        allowed(&self.worker, headers)
    }
}

fn allowed<'a>(
    (token, identity): &'a (String, Identity),
    headers: &HeaderMap,
) -> Result<&'a Identity, Refusal> {
    let given = headers
        .get(AUTHORIZATION)
        .and_then(|value| value.to_str().ok()?.strip_prefix("Bearer "));
    let given = given.unwrap_or_default().as_bytes();
    // Takes the same time wherever the difference is.
    let differs = given
        .iter()
        .zip(token.as_bytes())
        .fold(0, |all, (a, b)| all | (a ^ b));
    if given.len() == token.len() && differs == 0 {
        Ok(identity)
    } else {
        Err(Refusal::Unauthorized)
    }
}
