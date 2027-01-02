//! The keys of the store, the notes of their entries, and the shard of a task.
//!
//! | Key | Value |
//! |---|---|
//! | `codeq/tasks/<id>` | the task as JSON |
//! | `codeq/results/<id>` | the result as JSON |
//! | `codeq/q/<command>/<tenant>/pending/<priority>/<sequence>/<id>` | nothing, or a note |
//! | `codeq/q/<command>/<tenant>/inprog/<id>` | nothing, or a note |
//! | `codeq/q/<command>/<tenant>/done/<second>/<id>` | the status |
//!
//! A priority is one byte, a sequence and a second are eight bytes with the highest one first.
//! Commands are in lower case, and `_` stands for no tenant. No command, tenant or ID holds a
//! slash, but the bytes of a number can hold one.

use codeq_encoding::lowercase;

const TASKS: &str = "codeq/tasks/";
const RESULTS: &str = "codeq/results/";
const QUEUES: &str = "codeq/q/";
const PENDING: &str = "/pending/";
const IN_PROGRESS: &str = "/inprog/";
const DONE: &str = "/done/";

const HIGHEST_PRIORITY: u8 = 9;

/// Returns the key of a task.
pub fn task(id: &str) -> Vec<u8> {
    [TASKS, id].concat().into_bytes()
}

/// Returns the key of the result of a task.
pub fn result(id: &str) -> Vec<u8> {
    [RESULTS, id].concat().into_bytes()
}

/// Returns the limits of the keys of all tasks.
pub fn all_tasks() -> (Vec<u8>, Vec<u8>) {
    (TASKS.into(), b"codeq/tasks0".into())
}

/// Returns the key of a ready task. Tasks of one priority are in the order of `sequence`.
pub fn pending(command: &str, tenant: &str, priority: u8, sequence: u64, id: &str) -> Vec<u8> {
    let mut key = queue(command, tenant, PENDING, 11 + id.len());
    key.extend([priority, b'/']);
    numbered(key, sequence, id)
}

/// Returns the key of a task in progress.
pub fn in_progress(command: &str, tenant: &str, id: &str) -> Vec<u8> {
    let mut key = queue(command, tenant, IN_PROGRESS, id.len());
    key.extend(id.as_bytes());
    key
}

/// Returns the key of a finished task.
pub fn done(command: &str, tenant: &str, second: u64, id: &str) -> Vec<u8> {
    numbered(queue(command, tenant, DONE, 9 + id.len()), second, id)
}

/// Returns the limits of the keys of all queues.
pub fn all_queues() -> (Vec<u8>, Vec<u8>) {
    (QUEUES.into(), b"codeq/q0".into())
}

/// A ready task, as its key names it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Ready {
    /// The command in lower case.
    pub command: String,
    /// The tenant, empty for none.
    pub tenant: String,
    /// The priority.
    pub priority: u8,
    /// The place among the tasks of this priority.
    pub sequence: u64,
    /// The ID.
    pub id: String,
}

/// Reads the key of a ready task, or returns none for any other key.
pub fn read_pending(key: &[u8]) -> Option<Ready> {
    // A command can be called "pending", and a sequence can have the bytes of a slash. From its
    // end, a key has the ID, then a known number of bytes, then the name of the state.
    let rest = key.strip_prefix(QUEUES.as_bytes())?;
    let end = rest.iter().rposition(|c| *c == b'/')? + 1;
    let (head, id) = rest.split_at(end);
    let (head, &[priority, b'/', ref sequence @ .., _]) = head.split_last_chunk::<11>()? else {
        return None;
    };
    let queue = head.strip_suffix(PENDING.as_bytes())?;
    let (command, tenant) = std::str::from_utf8(queue).ok()?.split_once('/')?;
    if priority > HIGHEST_PRIORITY || tenant.is_empty() || tenant.contains('/') || id.is_empty() {
        return None;
    }
    Some(Ready {
        command: command.into(),
        tenant: if tenant == "_" {
            String::new()
        } else {
            tenant.into()
        },
        priority,
        sequence: u64::from_be_bytes(*sequence),
        id: std::str::from_utf8(id).ok()?.into(),
    })
}

fn queue(command: &str, tenant: &str, kind: &str, more: usize) -> Vec<u8> {
    let tenant = if tenant.is_empty() { "_" } else { tenant };
    let length = QUEUES.len() + command.len() + 1 + tenant.len() + kind.len() + more;
    let mut key = Vec::with_capacity(length);
    key.extend(QUEUES.as_bytes());
    key.extend(lowercase(command).as_bytes());
    key.push(b'/');
    key.extend(tenant.as_bytes());
    key.extend(kind.as_bytes());
    key
}

fn numbered(mut key: Vec<u8>, number: u64, id: &str) -> Vec<u8> {
    key.extend(number.to_be_bytes());
    key.push(b'/');
    key.extend(id.as_bytes());
    key
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used)]

    use super::*;

    #[test]
    fn a_ready_task_is_read_back_from_its_key() {
        for (tenant, sequence) in [
            ("acme", 1),
            ("", 0x2f2f_2f2f_2f2f_2f2f),
            ("pending", u64::MAX),
        ] {
            let key = pending("Render", tenant, 9, sequence, "a-b");
            let ready = read_pending(&key).unwrap();
            assert_eq!(
                (ready.command.as_str(), ready.tenant.as_str()),
                ("render", tenant)
            );
            assert_eq!(
                (ready.priority, ready.sequence, ready.id.as_str()),
                (9, sequence, "a-b")
            );
        }
        assert_eq!(read_pending(&in_progress("render", "acme", "a")), None);
    }
}
