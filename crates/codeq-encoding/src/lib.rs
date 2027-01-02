//! Text forms that are stored or sent: canonical JSON, times and variable-length integers.

pub mod json;
mod time;

pub use time::{WallTime, WallTimeError};

/// Returns `text` in lower case, one character for each one.
///
/// This is how the names in keys and the hosts of webhooks are written. [`str::to_lowercase`] has
/// two characters for `İ`, and for `Σ` looks at the letters around it.
pub fn lowercase(text: &str) -> String {
    let lower = |c: char| match c {
        'İ' => 'i',
        _ => c.to_lowercase().next().unwrap_or(c),
    };
    text.chars().map(lower).collect()
}
