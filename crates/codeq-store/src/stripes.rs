//! Locks for keys.

use std::hash::{BuildHasher, RandomState};

use tokio::sync::{Mutex, MutexGuard};

/// How many locks there are. Two keys rarely share one.
const COUNT: usize = 1 << 16;

/// One lock for each of many keys. It is held from the read of a key to the commit that depends
/// on it.
#[derive(Debug)]
pub(crate) struct Stripes {
    locks: Box<[Mutex<()>]>,
    hasher: RandomState,
}

impl Stripes {
    pub(crate) fn new() -> Self {
        let locks = std::iter::repeat_with(|| Mutex::const_new(()))
            .take(COUNT)
            .collect();
        Self {
            locks,
            hasher: RandomState::new(),
        }
    }

    /// Locks a key. Never wait for a second one meanwhile: two keys can share a lock.
    pub(crate) async fn lock(&self, key: &str) -> MutexGuard<'_, ()> {
        let hash = self.hasher.hash_one(key);
        let index = usize::try_from(hash % COUNT as u64).unwrap_or_default();
        self.locks[index].lock().await
    }
}
