#![allow(clippy::unwrap_used, clippy::panic)]

use std::io;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use eben::ErrorKind;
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
    mem_table_size: usize,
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
        let broken = failing(Box::new(from_fn(refuse_sync)));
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
            mem_table_size: 1 << 20,
        }
    }

    fn open(&self) -> Store {
        let files: Arc<dyn FileSystem> = Arc::new(self.memory.clone());
        let mut engine = engine_options(&self.options);
        engine.mem_table_size = self.mem_table_size;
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

fn failing(how: Box<dyn Injector>) -> Arc<Toggle<Box<dyn Injector>>> {
    Arc::new(Toggle::new(how))
}

fn refuse_sync(operation: &Operation<'_>) -> io::Result<()> {
    match operation.kind {
        OperationKind::Sync | OperationKind::SyncData | OperationKind::SyncTo => {
            Err(injected_error())
        }
        _ => Ok(()),
    }
}

fn refuse_room(operation: &Operation<'_>) -> io::Result<()> {
    match operation.kind {
        OperationKind::Write | OperationKind::WriteAt | OperationKind::Create => {
            Err(io::ErrorKind::StorageFull.into())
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
async fn the_first_unsynced_commit_is_synced_at_once_and_the_next_an_interval_later() {
    let bench = Bench::new(Durability::Within(NEVER));
    let store = bench.open();
    store.commit(one("first")).await.unwrap();
    eventually("the first commit is on the disk", || {
        bench.after_a_crash().has(b"first").unwrap()
    });
    store.commit(one("second")).await.unwrap();
    std::thread::sleep(Duration::from_millis(50));
    assert!(!bench.after_a_crash().has(b"second").unwrap());
    // Closing the store does not wait for the interval.
    tokio::task::spawn_blocking(move || store.close())
        .await
        .unwrap()
        .unwrap();
    assert!(bench.after_a_crash().has(b"second").unwrap());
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
async fn a_close_that_cannot_sync_the_last_commits_fails_and_is_reported() {
    let bench = Bench::new(Durability::Within(NEVER));
    let store = bench.open();
    store.commit(one("first")).await.unwrap();
    eventually("the first commit is on the disk", || {
        bench.after_a_crash().has(b"first").unwrap()
    });
    store.commit(one("second")).await.unwrap();
    bench.broken.set_enabled(true);
    for _ in 0..2 {
        store.close().unwrap_err();
    }
    assert_eq!(bench.losses(), 1);
}

#[tokio::test]
async fn after_a_loss_nothing_is_committed_even_if_the_disk_works_again() {
    let bench = Bench::new(Durability::Within(SOON));
    let store = bench.open();
    bench.broken.set_enabled(true);
    store.commit(one("k")).await.unwrap();
    eventually("the loss is reported", || bench.losses() > 0);
    bench.broken.set_enabled(false);
    store.commit(one("later")).await.unwrap_err();
    assert!(!store.has(b"later").unwrap());
    assert_eq!(bench.losses(), 1);
}

#[tokio::test]
async fn without_the_thread_that_syncs_nothing_is_committed() {
    let bench = Bench::new(Durability::Within(NEVER));
    let store = bench.open();
    let thread = spawn("codeq-sync", &store.writer, |_| panic!("in a sync"));
    thread.unwrap().join().unwrap_err();
    assert_eq!(bench.losses(), 1);
    // The engine itself is as good as before, and would take it.
    let outcome = store.commit(one("k")).await;
    assert!(matches!(outcome, Err(EngineError::Panicked)), "{outcome:?}");
    assert!(!store.has(b"k").unwrap());
}

#[tokio::test]
async fn a_log_of_the_engine_that_panics_is_reported() {
    for durability in [Durability::EachCommit, Durability::Within(SOON)] {
        let mut bench = Bench::new(durability);
        bench.broken = failing(Box::new(from_fn(|operation| {
            let is_log = operation.path.extension().is_some_and(|e| e == "log");
            assert!(!is_log, "in the thread of the log");
            Ok(())
        })));
        let store = bench.open();
        store.commit(one("before")).await.unwrap();
        bench.broken.set_enabled(true);
        let outcome = store.commit(one("k")).await;
        assert!(durability != Durability::EachCommit || outcome.is_err());
        eventually("the loss is reported", || bench.losses() == 1);
        store.commit(one("later")).await.unwrap_err();
    }
}

/// The engine stops all writes when its tables fall behind, and the record of a sync waits too.
/// That time is not the disk's, and must not keep the next commits from it.
#[tokio::test(flavor = "multi_thread")]
async fn a_sync_that_the_engine_has_held_back_does_not_delay_the_next_one() {
    const STALL: Duration = Duration::from_millis(600);
    let held = Arc::new(AtomicBool::new(true));
    let is_held = Arc::clone(&held);
    let mut bench = Bench::new(Durability::Within(SOON));
    bench.mem_table_size = 256 << 10;
    bench.broken = failing(Box::new(from_fn(move |operation| {
        let is_table = operation.path.extension().is_some_and(|e| e == "sst");
        while is_table && is_held.load(Ordering::SeqCst) {
            std::thread::sleep(Duration::from_millis(1));
        }
        Ok(())
    })));
    let store = Arc::new(bench.open());
    bench.broken.set_enabled(true);
    let writing = Arc::clone(&store);
    let count = Arc::new(AtomicUsize::new(0));
    let written = Arc::clone(&count);
    let writer = tokio::spawn(async move {
        for n in 0..64 {
            let mut batch = Batch::new();
            batch
                .set(format!("large{n}").as_bytes(), &[7; 32 << 10])
                .unwrap();
            writing.commit(batch).await.unwrap();
            written.fetch_add(1, Ordering::SeqCst);
        }
    });
    tokio::time::sleep(STALL).await;
    assert!(
        count.load(Ordering::SeqCst) < 64,
        "the engine has not stopped the writes"
    );
    held.store(false, Ordering::SeqCst);
    writer.await.unwrap();

    store.commit(one("after")).await.unwrap();
    let began = Instant::now();
    eventually("the commit after the stall is on the disk", || {
        bench.after_a_crash().has(b"after").unwrap()
    });
    assert!(began.elapsed() < STALL * 4, "{:?}", began.elapsed());
}

#[tokio::test]
async fn a_disk_that_takes_no_writes_is_reported() {
    let causes: [fn() -> Box<dyn Injector>; 2] = [
        || Box::new(Failure::always()),
        || Box::new(from_fn(refuse_room)),
    ];
    for durability in [Durability::EachCommit, Durability::Within(SOON)] {
        for cause in causes {
            let mut bench = Bench::new(durability);
            bench.broken = failing(cause());
            let store = bench.open();
            store.commit(one("before")).await.unwrap();
            bench.broken.set_enabled(true);
            let outcome = store.commit(one("k")).await;
            if durability == Durability::EachCommit {
                // The caller who hears of the failure is the first one, and so is the owner.
                outcome.unwrap_err();
                assert!(bench.losses() > 0);
            }
            eventually("the loss is reported", || bench.losses() > 0);
        }
    }
}

#[tokio::test]
async fn a_batch_that_is_refused_does_not_mean_that_the_log_is_lost() {
    for refusal in [
        EngineError::from(eben::Error::new(ErrorKind::InvalidBatch, "too many")),
        EngineError::from(eben::Error::new(ErrorKind::ResourceExhausted, "too large")),
    ] {
        assert!(refusal.is_refusal(), "{refusal}");
    }
    for loss in [
        EngineError::Panicked,
        // What the engine says when its log has ended before a record was on the disk.
        EngineError::from(eben::Error::new(ErrorKind::Closed, "abandoned")),
        EngineError::from(eben::Error::io("write", io::ErrorKind::StorageFull.into())),
        EngineError::from(eben::Error::new(ErrorKind::Background, "flush")),
        EngineError::from(eben::Error::internal("sequence")),
    ] {
        assert!(!loss.is_refusal(), "{loss}");
    }
}

#[tokio::test]
async fn a_thread_that_panics_is_reported_and_takes_no_more_commits() {
    let bench = Bench::new(Durability::EachCommit);
    let mut store = bench.open();
    let (commits, mut requests) = Commits::channel();
    std::mem::replace(&mut store.commits, commits).close();
    let thread = spawn("codeq-commit", &store.writer, move |_| {
        let request = requests.blocking_recv();
        panic!("in the middle of {request:?}");
    });
    store.threads.lock().unwrap().push(thread.unwrap());

    let first = store.commit(one("first")).await;
    assert!(matches!(first, Err(EngineError::Panicked)), "{first:?}");
    eventually("the loss is reported", || bench.losses() == 1);
    let second = store.commit(one("second")).await;
    assert!(matches!(second, Err(EngineError::Panicked)), "{second:?}");
    assert!(matches!(store.close(), Err(EngineError::Panicked)));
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

#[tokio::test(flavor = "multi_thread")]
async fn a_store_can_be_closed_while_others_read_from_it() {
    for _ in 0..20 {
        let store = Arc::new(Bench::new(Durability::Within(NEVER)).open());
        for n in 0..100 {
            store.commit(one(&format!("k{n}"))).await.unwrap();
        }
        let readers: Vec<_> = (0..4)
            .map(|_| {
                let store = Arc::clone(&store);
                std::thread::spawn(move || {
                    loop {
                        match store.entries(b"k", b"l") {
                            Ok(found) => assert_eq!(found.len(), 100),
                            Err(EngineError::Closed) => break,
                            Err(error) => panic!("{error}"),
                        }
                    }
                })
            })
            .collect();
        std::thread::sleep(Duration::from_millis(2));
        store.close().unwrap();
        for reader in readers {
            reader.join().unwrap();
        }
    }
}

#[tokio::test]
async fn a_store_that_is_dropped_keeps_its_commits_and_can_be_opened_again() {
    let bench = Bench::new(Durability::Within(NEVER));
    let store = bench.open();
    for key in ["first", "second"] {
        store.commit(one(key)).await.unwrap();
    }
    drop(store);
    assert!(bench.after_a_crash().has(b"second").unwrap());
    assert!(bench.open().has(b"first").unwrap());
}

#[test]
fn a_store_closes_once() {
    let bench = Bench::new(Durability::Within(NEVER));
    let store = bench.open();
    store.close().unwrap();
    store.close().unwrap();
    bench.open();
}
