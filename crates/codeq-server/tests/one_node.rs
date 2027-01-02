//! A server as a process of its own: the life of a task over HTTP, and what is left after a kill.

#![allow(clippy::unwrap_used, clippy::expect_used, clippy::panic)]

use std::collections::BTreeSet;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::thread;
use std::time::{Duration, Instant};

use serde_json::{Value, json};
use tempfile::NamedTempFile;

const PRODUCER: &str = r#"{"token":"produce","subject":"p","raw":{"tenantId":"acme"}}"#;
const WORKER: &str = r#"{"token":"work","subject":"w-1","raw":{"tenantId":"acme"}}"#;

struct Server {
    process: Child,
    port: u16,
    /// A file, because the server waits for whoever does not read a pipe.
    said: NamedTempFile,
}

impl Server {
    /// Starts a server on a directory, and returns once it listens.
    fn start(dir: &Path) -> Self {
        (0..5)
            .find_map(|_| Self::try_start(dir))
            .expect("five ports in a row were taken")
    }

    /// Returns none if another process has taken the port since it was found free. Any other end
    /// of the server fails the test.
    fn try_start(dir: &Path) -> Option<Self> {
        let port = free_port();
        let said = NamedTempFile::new().unwrap();
        let mut command = Command::new(env!("CARGO_BIN_EXE_codeq-server"));
        settings(&mut command, dir, port);
        let process = command.stderr(said.reopen().unwrap()).spawn().unwrap();
        let mut server = Self {
            process,
            port,
            said,
        };
        let deadline = Instant::now() + Duration::from_secs(30);
        loop {
            let ended = server.process.try_wait().unwrap();
            let text = server.said();
            // A connection would prove only that somebody listens.
            if text.contains("the server listens on") {
                return Some(server);
            }
            if let Some(status) = ended {
                assert!(text.contains("Address already in use"), "{status}: {text}");
                return None;
            }
            assert!(
                Instant::now() < deadline,
                "the server does not listen: {text}"
            );
            thread::sleep(Duration::from_millis(5));
        }
    }

    fn said(&self) -> String {
        std::fs::read_to_string(self.said.path()).unwrap_or_default()
    }

    fn client(&self) -> Client {
        Client(BufReader::new(
            TcpStream::connect(("127.0.0.1", self.port)).unwrap(),
        ))
    }

    fn kill(mut self) {
        self.process.kill().unwrap();
        self.process.wait().unwrap();
    }
}

impl Drop for Server {
    fn drop(&mut self) {
        // It has ended already if the test killed it.
        self.process.kill().ok();
        self.process.wait().ok();
        if thread::panicking() {
            writeln!(std::io::stderr(), "the server said: {}", self.said()).ok();
        }
    }
}

fn free_port() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.local_addr().unwrap().port()
}

fn settings(command: &mut Command, dir: &Path, port: u16) {
    command
        .env("PORT", port.to_string())
        .env(
            "PERSISTENCE_CONFIG",
            json!({"path": dir, "fsyncOnCommit": true}).to_string(),
        )
        .env("PRODUCER_AUTH_CONFIG", PRODUCER)
        .env("WORKER_AUTH_CONFIG", WORKER);
}

/// One connection to the server.
struct Client(BufReader<TcpStream>);

impl Client {
    /// Posts a body, and returns the status and the answer. Fails when the server is gone.
    fn try_post(&mut self, token: &str, path: &str, body: &Value) -> std::io::Result<(u16, Value)> {
        let body = body.to_string();
        let request = format!(
            "POST /v1/codeq/tasks{path} HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer {token}\r\n\
             Content-Length: {}\r\n\r\n{body}",
            body.len()
        );
        self.0.get_mut().write_all(request.as_bytes())?;
        let (mut status, mut length) = (None, 0);
        loop {
            let mut line = String::new();
            if self.0.read_line(&mut line)? == 0 {
                return Err(std::io::ErrorKind::UnexpectedEof.into());
            }
            let line = line.trim_end().to_ascii_lowercase();
            if status.is_none() {
                status = line.split(' ').nth(1).map(|code| code.parse().unwrap());
            } else if let Some(value) = line.strip_prefix("content-length: ") {
                length = value.parse().unwrap();
            } else if line.is_empty() {
                break;
            }
        }
        let mut answer = vec![0; length];
        self.0.read_exact(&mut answer)?;
        Ok((
            status.unwrap(),
            serde_json::from_slice(&answer).unwrap_or(Value::Null),
        ))
    }

    fn post(&mut self, token: &str, path: &str, body: &Value) -> (u16, Value) {
        self.try_post(token, path, body).unwrap()
    }
}

#[test]
fn a_task_is_created_claimed_and_finished_once() {
    let dir = tempfile::tempdir().unwrap();
    let server = Server::start(dir.path());
    let mut client = server.client();
    let new = json!({"command": "Render", "payload": {"b": 1, "a": "<"}, "priority": 3});

    assert_eq!(client.post("work", "", &new).0, 401);
    let (status, created) = client.post("produce", "", &new);
    assert_eq!((status, &created["status"]), (202, &json!("PENDING")));
    assert_eq!(created["payload"], r#"{"a":"\u003c","b":1}"#);

    let claim = json!({"commands": ["render"], "leaseSeconds": 60});
    let (status, claimed) = client.post("work", "/claim", &claim);
    assert_eq!((status, &claimed["id"]), (200, &created["id"]));
    assert_eq!(
        (&claimed["workerId"], &claimed["attempts"]),
        (&json!("w-1"), &json!(1))
    );
    assert_eq!(client.post("work", "/claim", &claim).0, 204);

    let path = format!("/{}/result", created["id"].as_str().unwrap());
    let result = json!({"status": "COMPLETED", "result": {"ok": true}});
    let (status, record) = client.post("work", &path, &result);
    assert_eq!((status, &record["result"]), (200, &json!({"ok": true})));
    let (status, refusal) = client.post("work", &path, &result);
    assert_eq!(
        (status, &refusal["error"]),
        (409, &json!("task_not_in_progress"))
    );
    assert_eq!(client.post("work", "/unknown/result", &result).0, 404);
}

#[test]
fn an_acknowledged_task_survives_a_kill() {
    let dir = tempfile::tempdir().unwrap();
    let server = Server::start(dir.path());
    let producers: Vec<_> = (0..8)
        .map(|_| {
            let mut client = server.client();
            thread::spawn(move || {
                let new = json!({"command": "render", "payload": 1});
                let mut acknowledged = Vec::new();
                while let Ok((202, task)) = client.try_post("produce", "", &new) {
                    acknowledged.push(task["id"].as_str().unwrap().to_owned());
                }
                acknowledged
            })
        })
        .collect();
    thread::sleep(Duration::from_millis(500));
    server.kill();
    let acknowledged: Vec<_> = producers
        .into_iter()
        .flat_map(|p| p.join().unwrap())
        .collect();
    assert!(!acknowledged.is_empty());

    let server = Server::start(dir.path());
    let mut client = server.client();
    let mut claimed = BTreeSet::new();
    while let (200, task) = client.post("work", "/claim", &json!({"commands": ["render"]})) {
        assert!(
            claimed.insert(task["id"].as_str().unwrap().to_owned()),
            "claimed twice: {task}"
        );
    }
    let missing: Vec<_> = acknowledged
        .iter()
        .filter(|id| !claimed.contains(*id))
        .collect();
    assert!(
        missing.is_empty(),
        "{} of {} are missing",
        missing.len(),
        acknowledged.len()
    );
}

/// A message that nobody hears must not become a panic, which would end a process with 101.
#[test]
fn a_server_that_nobody_hears_does_not_panic() {
    let (reader, writer) = std::io::pipe().unwrap();
    drop(reader);
    let status = Command::new(env!("CARGO_BIN_EXE_codeq-server"))
        .env_remove("PERSISTENCE_CONFIG")
        .stderr(writer)
        .status()
        .unwrap();
    // It complains that it has no settings, and ends.
    assert_eq!(status.code(), Some(1));
}

/// A limit on the size of a file stands for a disk that fails.
#[test]
fn a_server_that_loses_its_log_ends_even_if_nobody_hears() {
    let dir = tempfile::tempdir().unwrap();
    let (mut server, said) = (0..5)
        .find_map(|_| {
            let port = free_port();
            let mut limited = Command::new("sh");
            limited.args([
                "-c",
                "trap '' XFSZ; ulimit -f 4096; exec \"$0\"",
                env!("CARGO_BIN_EXE_codeq-server"),
            ]);
            settings(&mut limited, dir.path(), port);
            let mut process = limited.stderr(Stdio::piped()).spawn().unwrap();
            let mut said = BufReader::new(process.stderr.take().unwrap());
            let server = Server {
                process,
                port,
                said: NamedTempFile::new().unwrap(),
            };
            let mut text = String::new();
            while !text.contains("the server listens on") {
                if said.read_line(&mut text).unwrap() == 0 {
                    assert!(text.contains("Address already in use"), "{text}");
                    return None;
                }
            }
            std::fs::write(server.said.path(), &text).unwrap();
            Some((server, said))
        })
        .expect("five ports in a row were taken");
    // Nobody reads from here on.
    drop(said);
    let body = json!({"command": "FILL", "payload": "x".repeat(100_000)});
    let mut client = server.client();
    // A server that is stuck does not answer, and does not close the connection.
    let limit = Some(Duration::from_secs(20));
    client.0.get_ref().set_read_timeout(limit).unwrap();
    let refused = (0..200).any(|_| !matches!(client.try_post("produce", "", &body), Ok((202, _))));
    assert!(refused, "the limit was never reached");
    let deadline = Instant::now() + Duration::from_secs(20);
    let status = loop {
        if let Some(status) = server.process.try_wait().unwrap() {
            break status;
        }
        assert!(
            Instant::now() < deadline,
            "the server goes on without a log"
        );
        thread::sleep(Duration::from_millis(5));
    };
    assert_eq!(status.code(), Some(1));
}
