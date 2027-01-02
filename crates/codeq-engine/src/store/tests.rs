#![allow(clippy::unwrap_used, clippy::panic)]

use std::io;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use eben_vfs::testing::{Failure, Injector, Toggle, from_fn, inject, injected_error};
use eben_vfs::{FileSystem, MemFs, Operation, OperationKind};

use super::*;

const NEVER: Duration = Duration::from_secs(3600);
const SOON: Duration = Duration::from_millis(5);

/// A store in memory whose disk can lose its power, or refuse to sync.
struct Bench {
    memory: MemFs,
    broken: Arc<Toggle<Box<dyn Injector>>>,
    losses: Arc<AtomicUsize>,
    options: StoreOptions,
}

impl Bench {
    fn new(durability: Durability) -> Self {
        Self::on(MemFs::crashable(), durability)
    }

    fn on(memory: MemFs, durability: Durability) -> Self {
        let losses = Arc::new(AtomicUsize::new(0));
        let counted = Arc::clone(&losses);
        let on_loss: OnLoss = Arc::new(move |_| {
            counted.fetch_add(1, Ordering::SeqCst);
        });
        let broken = Arc::new(Toggle::new(
            Box::new(from_fn(refuse_sync)) as Box<dyn Injector>
        ));
        let options = StoreOptions {
            durability,
            on_loss,
            cache_size: 8 << 20,
        };
        Self {
            memory,
            broken,
            losses,
            options,
        }
    }

    fn open(&self) -> Store {
        let files: Arc<dyn FileSystem> = Arc::new(self.memory.clone());
        let mut engine = engine_options(&self.options);
        engine.file_system = Some(inject(files, Arc::clone(&self.broken)));
        Store::open_with(Path::new("store"), &self.options, engine).unwrap()
    }

    /// The store after a loss of power that only what was synced survives.
    fn after_a_crash(&self) -> Store {
        Self::on(
            self.memory.crash_clone(|| false).unwrap(),
            Durability::EachCommit,
        )
        .open()
    }

    fn losses(&self) -> usize {
        self.losses.load(Ordering::SeqCst)
    }
}

fn refuse_sync(operation: &Operation<'_>) -> io::Result<()> {
    match operation.kind {
        OperationKind::Sync | OperationKind::SyncData | OperationKind::SyncTo => {
            Err(injected_error())
        }
        _ => Ok(()),
    }
}

fn one(key: &str) -> Batch {
    let mut batch = Batch::new();
    batch.set(key.as_bytes(), b"value").unwrap();
    batch
}

fn eventually(what: &str, mut holds: impl FnMut() -> bool) {
    let deadline = Instant::now() + Duration::from_secs(10);
    while !holds() {
        assert!(Instant::now() < deadline, "not in time: {what}");
        std::thread::sleep(Duration::from_millis(1));
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn a_durable_commit_survives_a_loss_of_power() {
    let bench = Bench::new(Durability::EachCommit);
    let store = Arc::new(bench.open());
    let mut writers = tokio::task::JoinSet::new();
    for n in 0..300 {
        let store = Arc::clone(&store);
        writers.spawn(async move { store.commit(one(&format!("k{n}"))).await });
    }
    for outcome in writers.join_all().await {
        outcome.unwrap();
    }
    let left = bench.after_a_crash();
    for n in 0..300 {
        assert!(left.has(format!("k{n}").as_bytes()).unwrap(), "k{n}");
    }
}

#[tokio::test]
async fn a_quiet_store_syncs_its_last_commit() {
    let bench = Bench::new(Durability::Within(SOON));
    let store = bench.open();
    for key in ["first", "second"] {
        store.commit(one(key)).await.unwrap();
        eventually(key, || bench.after_a_crash().has(key.as_bytes()).unwrap());
    }
}

#[tokio::test]
async fn a_commit_that_was_not_synced_is_lost_with_the_power_and_kept_by_a_close() {
    let bench = Bench::new(Durability::Within(NEVER));
    let store = bench.open();
    store.commit(one("k")).await.unwrap();
    assert!(!bench.after_a_crash().has(b"k").unwrap());
    tokio::task::spawn_blocking(move || store.close())
        .await
        .unwrap()
        .unwrap();
    assert!(bench.after_a_crash().has(b"k").unwrap());
}

#[tokio::test]
async fn a_durable_commit_that_cannot_be_synced_is_refused_and_reported() {
    let bench = Bench::new(Durability::EachCommit);
    let store = bench.open();
    store.commit(one("before")).await.unwrap();
    bench.broken.set_enabled(true);
    store.commit(one("k")).await.unwrap_err();
    assert!(bench.losses() > 0);
    // The disk works again, but the log has a hole.
    bench.broken.set_enabled(false);
    store.commit(one("later")).await.unwrap_err();
    assert!(bench.after_a_crash().has(b"before").unwrap());
}

#[tokio::test]
async fn a_failed_sync_is_reported_without_another_commit() {
    let bench = Bench::new(Durability::Within(SOON));
    let store = bench.open();
    bench.broken.set_enabled(true);
    store.commit(one("k")).await.unwrap();
    eventually("the loss is reported", || bench.losses() > 0);
}

#[tokio::test]
async fn a_disk_that_takes_no_writes_is_reported() {
    for durability in [Durability::EachCommit, Durability::Within(SOON)] {
        let mut bench = Bench::new(durability);
        bench.broken = Arc::new(Toggle::new(Box::new(Failure::always()) as Box<dyn Injector>));
        let store = bench.open();
        bench.broken.set_enabled(true);
        // Without a sync for each commit the writer learns of it later.
        store.commit(one("k")).await.ok();
        eventually("the loss is reported", || bench.losses() > 0);
    }
}

#[tokio::test]
async fn entries_are_read_between_their_limits() {
    let store = Bench::new(Durability::EachCommit).open();
    for key in ["a", "b1", "b2", "c"] {
        store.commit(one(key)).await.unwrap();
    }
    let found: Vec<_> = store
        .entries(b"b", b"c")
        .unwrap()
        .into_iter()
        .map(|(key, _)| key)
        .collect();
    assert_eq!(found, [b"b1", b"b2"]);
}

#[tokio::test(flavor = "multi_thread")]
async fn a_store_can_be_closed_while_others_write_to_it() {
    for durability in [Durability::EachCommit, Durability::Within(NEVER)] {
        let bench = Bench::new(durability);
        let store = Arc::new(bench.open());
        let mut writers = tokio::task::JoinSet::new();
        for writer in 0..8 {
            let store = Arc::clone(&store);
            writers.spawn(async move {
                let mut kept = Vec::new();
                for n in 0.. {
                    let key = format!("{writer}-{n}");
                    match store.commit(one(&key)).await {
                        Ok(()) => kept.push(key),
                        Err(EngineError::Closed) => break,
                        Err(error) => panic!("{error}"),
                    }
                }
                kept
            });
        }
        tokio::time::sleep(SOON).await;
        let closing = Arc::clone(&store);
        tokio::task::spawn_blocking(move || closing.close())
            .await
            .unwrap()
            .unwrap();
        let kept = writers.join_all().await.concat();
        assert!(!kept.is_empty());
        assert!(matches!(store.get(b"0-0"), Err(EngineError::Closed)));
        let left = bench.after_a_crash();
        for key in kept {
            assert!(left.has(key.as_bytes()).unwrap(), "{key}");
        }
    }
}

#[test]
fn a_store_closes_once() {
    let bench = Bench::new(Durability::Within(NEVER));
    let store = bench.open();
    store.close().unwrap();
    store.close().unwrap();
    bench.open();
}
