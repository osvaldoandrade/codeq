//! Changes that are written together.

use crate::error::Result;

/// Changes of a store that are written together or not at all.
#[derive(Debug, Default)]
pub struct Batch(pub(crate) eben::Batch);

impl Batch {
    /// Returns a batch without changes.
    pub fn new() -> Self {
        Self::default()
    }

    /// Adds the value of a key.
    pub fn set(&mut self, key: &[u8], value: &[u8]) -> Result<()> {
        Ok(self.0.set(key, value)?)
    }

    /// Adds the removal of a key.
    pub fn delete(&mut self, key: &[u8]) -> Result<()> {
        Ok(self.0.delete(key)?)
    }

    /// Whether there is nothing to write.
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    /// Adds the changes of another batch after the ones of this one.
    pub(crate) fn append(&mut self, other: &Self) -> Result<()> {
        Ok(self.0.append(&other.0)?)
    }
}
