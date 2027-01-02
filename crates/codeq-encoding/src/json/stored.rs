//! Reading a record.

use std::borrow::Cow;

use serde::de::DeserializeOwned;

/// Reads the JSON of a stored task or result, as [`to_stored`] writes it and as a client can have
/// sent it.
///
/// `serde_json` alone reads most records, but not one in which half of a surrogate pair is escaped,
/// such as `"\ud83d"`. It refuses that in a `String`, and in [`Bytes`] it is three bytes that no
/// character has. Here it is U+FFFD, and bytes that are no UTF-8 stay as they are, also the same
/// three.
///
/// [`to_stored`]: super::to_stored
/// [`Bytes`]: super::Bytes
pub fn from_stored<T: DeserializeOwned>(record: &[u8]) -> serde_json::Result<T> {
    serde_json::from_slice(&with_whole_characters(record))
}

/// Writes `\ufffd` in place of every escape that is half of a pair.
fn with_whole_characters(json: &[u8]) -> Cow<'_, [u8]> {
    let mut out = Vec::new();
    let mut copied = 0;
    let mut at = 0;
    // A backslash is in a string, or the text is no JSON.
    while let Some(next) = json[at..].iter().position(|byte| *byte == b'\\') {
        at += next;
        let Some(unit) = escaped_unit(&json[at..]) else {
            at = json.len().min(at + 2);
            continue;
        };
        let is_half = |unit| (0xd800..0xe000).contains(&unit);
        let second = escaped_unit(&json[at + ESCAPE..]);
        if !is_half(unit) {
            at += ESCAPE;
        } else if unit < 0xdc00 && second.is_some_and(|unit| (0xdc00..0xe000).contains(&unit)) {
            at += 2 * ESCAPE;
        } else {
            out.extend_from_slice(&json[copied..at]);
            out.extend_from_slice(b"\\ufffd");
            at += ESCAPE;
            copied = at;
        }
    }
    if copied == 0 {
        return Cow::Borrowed(json);
    }
    out.extend_from_slice(&json[copied..]);
    Cow::Owned(out)
}

/// The length of `\ud83d`.
const ESCAPE: usize = 6;

/// Returns the number in the escape with which `text` begins, when it has one.
fn escaped_unit(text: &[u8]) -> Option<u32> {
    let digits = text.get(..ESCAPE)?.strip_prefix(b"\\u")?;
    digits.iter().try_fold(0, |unit, digit| {
        Some(unit * 16 + char::from(*digit).to_digit(16)?)
    })
}
