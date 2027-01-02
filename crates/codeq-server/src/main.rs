//! The codeQ server.

use std::error::Error;
use std::io::Write;
use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use axum::serve::ListenerExt;
use codeq_engine::{Durability, OnLoss, Store, StoreOptions};
use codeq_http::{Access, Identity};
use codeq_store::Tasks;
use jiff::tz::TimeZone;
use serde::Deserialize;
use tokio::net::TcpListener;
use tokio::signal::unix::{SignalKind, signal};

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Persistence {
    path: PathBuf,
    #[serde(default)]
    fsync_on_commit: bool,
    #[serde(default = "default_sync_interval")]
    sync_interval_ms: u64,
}

const fn default_sync_interval() -> u64 {
    100
}

#[derive(Deserialize)]
struct StaticToken {
    token: String,
    subject: String,
    raw: Claims,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Claims {
    #[serde(default)]
    tenant_id: String,
}

#[tokio::main]
async fn main() -> ExitCode {
    match run().await {
        Ok(()) => ExitCode::SUCCESS,
        Err(error) => {
            complain(&format!("the server ends: {error}"));
            ExitCode::FAILURE
        }
    }
}

async fn run() -> Result<(), Box<dyn Error>> {
    let persistence: Persistence = setting("PERSISTENCE_CONFIG")?;
    let access = Access {
        producer: token("PRODUCER_AUTH_CONFIG")?,
        worker: token("WORKER_AUTH_CONFIG")?,
    };
    let on_loss: OnLoss = Arc::new(|error| {
        complain(&format!("the log of the store is lost: {error}"));
        std::process::exit(1);
    });
    let durability = if persistence.fsync_on_commit {
        Durability::EachCommit
    } else {
        Durability::Within(Duration::from_millis(persistence.sync_interval_ms))
    };
    let options = StoreOptions {
        durability,
        on_loss,
        cache_size: 256 << 20,
    };
    let store = Arc::new(Store::open(&persistence.path, &options)?);
    let zone = TimeZone::get("America/Sao_Paulo")?;
    let tasks = Arc::new(Tasks::open(Arc::clone(&store), zone)?);

    let host = std::env::var("BIND_ADDR").unwrap_or_else(|_| "127.0.0.1".into());
    let port = std::env::var("PORT").unwrap_or_else(|_| "8080".into());
    let listener = TcpListener::bind(format!("{host}:{port}")).await?;
    complain(&format!("the server listens on {}", listener.local_addr()?));
    let listener = listener.tap_io(|connection| {
        // Without it small answers wait for each other. A connection works without it too.
        connection.set_nodelay(true).ok();
    });
    let mut stop = signal(SignalKind::terminate())?;
    axum::serve(listener, codeq_http::router(tasks, access))
        .with_graceful_shutdown(async move {
            stop.recv().await;
        })
        .await?;
    Ok(tokio::task::spawn_blocking(move || store.close()).await??)
}

fn token(name: &str) -> Result<(String, Identity), Box<dyn Error>> {
    let StaticToken {
        token,
        subject,
        raw,
    } = setting(name)?;
    Ok((
        token,
        Identity {
            subject,
            tenant: raw.tenant_id,
        },
    ))
}

fn setting<T: for<'de> Deserialize<'de>>(name: &str) -> Result<T, Box<dyn Error>> {
    let text = std::env::var(name).map_err(|_| format!("{name} is not set"))?;
    serde_json::from_str(&text).map_err(|error| format!("{name}: {error}").into())
}

/// Says something on the standard error. Nobody may be there to hear it: that must neither stop the
/// server nor keep it from ending.
fn complain(message: &str) {
    writeln!(std::io::stderr(), "{message}").ok();
}
