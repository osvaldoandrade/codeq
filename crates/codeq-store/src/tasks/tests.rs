#![allow(clippy::unwrap_used, clippy::panic)]

use std::future::Future;
use std::pin::pin;
use std::task::{Context, Poll, Waker};

use codeq_engine::{Durability, StoreOptions};
use tempfile::TempDir;

use super::*;

const MINUTE: SignedDuration = SignedDuration::from_mins(1);

fn open(dir: &TempDir) -> Tasks {
    let options = StoreOptions {
        durability: Durability::EachCommit,
        on_loss: Arc::new(|error| panic!("{error}")),
        cache_size: 1 << 20,
    };
    let store = Arc::new(Store::open(dir.path(), &options).unwrap());
    Tasks::open(store, TimeZone::UTC).unwrap()
}

fn new(priority: i64) -> NewTask {
    NewTask {
        command: "Render".into(),
        payload: "{}".into(),
        priority: Priority::nearest(priority),
        max_attempts: 5,
        tenant: "acme".into(),
    }
}

async fn claim(tasks: &Tasks, lease: SignedDuration) -> Result<Option<Task>> {
    tasks
        .claim_next("w", "acme", &["RENDER".to_owned()], lease)
        .await
}

async fn claimed(tasks: &Tasks) -> Option<String> {
    claim(tasks, MINUTE).await.unwrap().map(|task| task.id)
}

#[tokio::test]
async fn the_highest_priority_goes_first_and_then_the_oldest_also_after_a_restart() {
    let dir = TempDir::new().unwrap();
    let tasks = open(&dir);
    let mut ids = Vec::new();
    for priority in [0, 9, 4, 9, 0, 4] {
        ids.push(tasks.create_task(new(priority)).await.unwrap().id);
    }
    let want: Vec<_> = [1, 3, 2, 5, 0, 4].map(|n: usize| ids[n].clone()).into();
    let mut got = Vec::new();
    for _ in 0..3 {
        got.extend(claimed(&tasks).await);
    }
    drop(tasks);
    let tasks = open(&dir);
    while let Some(id) = claimed(&tasks).await {
        got.push(id);
    }
    assert_eq!(got, want);
}

#[tokio::test]
async fn a_lease_that_is_longer_than_the_calendar_ends_with_it() {
    let dir = TempDir::new().unwrap();
    let tasks = open(&dir);
    let id = tasks.create_task(new(0)).await.unwrap().id;
    let task = claim(&tasks, SignedDuration::MAX).await.unwrap().unwrap();
    assert_eq!(task.id, id);
    assert!(
        task.lease_until.starts_with("9999-12-"),
        "{}",
        task.lease_until
    );
}

#[tokio::test]
async fn a_claim_that_is_dropped_gives_its_task_to_the_next_one() {
    let dir = TempDir::new().unwrap();
    let tasks = open(&dir);
    let first = tasks.create_task(new(0)).await.unwrap().id;
    tasks.create_task(new(0)).await.unwrap();
    let stripe = tasks.stripes.lock(&first).await;
    {
        let mut waiting = pin!(claim(&tasks, MINUTE));
        let state = waiting
            .as_mut()
            .poll(&mut Context::from_waker(Waker::noop()));
        assert!(matches!(state, Poll::Pending), "{state:?}");
    }
    drop(stripe);
    assert_eq!(claimed(&tasks).await, Some(first));
}

#[tokio::test]
async fn a_claim_that_panics_gives_its_task_to_the_next_one() {
    let dir = TempDir::new().unwrap();
    let tasks = Arc::new(open(&dir));
    let id = tasks.create_task(new(0)).await.unwrap().id;
    let other = Arc::clone(&tasks);
    let queue = ("render".to_owned(), "acme".to_owned());
    let panicked = std::thread::spawn(move || {
        let _taken = other.take(&queue).unwrap();
        panic!("in the middle of a claim");
    });
    panicked.join().unwrap_err();
    assert_eq!(claimed(&tasks).await, Some(id));
}

#[tokio::test]
async fn a_claim_that_fails_gives_its_task_to_the_next_one() {
    let dir = TempDir::new().unwrap();
    let tasks = open(&dir);
    let id = tasks.create_task(new(0)).await.unwrap().id;
    tasks.store.close().unwrap();
    claim(&tasks, MINUTE).await.unwrap_err();
    let (_, hint) = tasks.ready().values_mut().next().unwrap().pop().unwrap();
    assert_eq!(hint.id, id);
}

#[tokio::test]
async fn an_entry_without_a_task_to_claim_is_dropped_and_the_next_one_taken() {
    let dir = TempDir::new().unwrap();
    let tasks = open(&dir);
    let mut ids = Vec::new();
    for _ in 0..5 {
        ids.push(tasks.create_task(new(0)).await.unwrap().id);
    }
    // One cannot be read, one is gone, one is finished, and one is of another tenant.
    let mut batch = Batch::new();
    batch.set(&keys::task(&ids[0]), b"{").unwrap();
    batch.delete(&keys::task(&ids[1])).unwrap();
    for (id, from, to) in [
        (&ids[2], "PENDING\"", "COMPLETED\""),
        (&ids[3], "acme", "other"),
    ] {
        let body = tasks.store.get(&keys::task(id)).unwrap().unwrap();
        let body = String::from_utf8(body).unwrap().replace(from, to);
        batch.set(&keys::task(id), body.as_bytes()).unwrap();
    }
    tasks.store.commit(batch).await.unwrap();

    assert_eq!(claimed(&tasks).await.as_ref(), Some(&ids[4]));
    assert_eq!(claimed(&tasks).await, None);
    let (start, end) = keys::all_queues();
    let left = tasks.store.entries(&start, &end).unwrap();
    assert!(
        left.iter()
            .all(|(key, _)| keys::read_pending(key).is_none())
    );
    // What the entry led to stays as it is.
    assert!(tasks.store.has(&keys::task(&ids[0])).unwrap());
}
