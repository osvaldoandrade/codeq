//! JSON as codeQ stores and sends it.
//!
//! [`canonical`] is the stored form of a payload: no white space, sorted keys, numbers as they
//! were written. [`to_html_safe`] writes an answer of the API. Both escape `<`, `>` and `&`, and
//! the line separators U+2028 and U+2029, as the answers always did. [`to_stored`] and
//! [`to_event`] write records and the bodies of callbacks, each with escapes of its own. A field
//! of a record that can hold any bytes is [`Bytes`], and [`from_stored`] reads the record.

use std::io;

use serde::Serialize;
use serde_json::ser::{CharEscape, CompactFormatter, Formatter};

mod bytes;
mod canonical;
mod number;
mod stored;
mod text;

pub use bytes::Bytes;
pub use canonical::{InvalidJson, canonical};
pub use stored::from_stored;

/// Returns `value` as JSON in which no text can end an HTML element.
pub fn to_html_safe(value: &impl Serialize) -> serde_json::Result<Vec<u8>> {
    write_with(Escapes::Html, value)
}

/// Returns `value` as the JSON of a stored task or result. Nothing but quotes, backslashes and
/// control characters is escaped.
pub fn to_stored(value: &impl Serialize) -> serde_json::Result<Vec<u8>> {
    write_with(Escapes::Stored, value)
}

/// Returns `value` as the JSON that a callback sends, and that its signature covers. The line
/// separators are escaped, and what could end an HTML element is not.
pub fn to_event(value: &impl Serialize) -> serde_json::Result<Vec<u8>> {
    write_with(Escapes::Lines, value)
}

fn write_with(escapes: Escapes, value: &impl Serialize) -> serde_json::Result<Vec<u8>> {
    let mut out = Vec::with_capacity(512);
    value.serialize(&mut serde_json::Serializer::with_formatter(
        &mut out, escapes,
    ))?;
    Ok(out)
}

/// What is escaped besides quotes, backslashes and control characters.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Escapes {
    /// What could end an HTML element, and the line separators.
    Html,
    /// The line separators.
    Lines,
    /// Nothing, and the two rarest control characters have no letter.
    Stored,
}

impl Escapes {
    const fn of_text(self) -> &'static [char] {
        match self {
            Self::Html => &['<', '>', '&', '\u{2028}', '\u{2029}'],
            Self::Lines => &['\u{2028}', '\u{2029}'],
            Self::Stored => &[],
        }
    }
}

/// Returns the escape of a character that no JSON string has as it is.
const fn required(character: u8) -> Option<CharEscape> {
    Some(match character {
        b'"' => CharEscape::Quote,
        b'\\' => CharEscape::ReverseSolidus,
        b'\n' => CharEscape::LineFeed,
        b'\r' => CharEscape::CarriageReturn,
        b'\t' => CharEscape::Tab,
        0x8 => CharEscape::Backspace,
        0xc => CharEscape::FormFeed,
        0..0x20 => CharEscape::AsciiControl(character),
        _ => return None,
    })
}

impl Escapes {
    fn write_text<W: ?Sized + io::Write>(&mut self, writer: &mut W, text: &str) -> io::Result<()> {
        let mut rest = text;
        let next = |text: &str| {
            let mut bytes = text.bytes().enumerate();
            bytes.find_map(|(at, byte)| Some((at, required(byte)?)))
        };
        while let Some((at, escape)) = next(rest) {
            self.write_string_fragment(writer, &rest[..at])?;
            self.write_char_escape(writer, escape)?;
            rest = &rest[at + 1..];
        }
        self.write_string_fragment(writer, rest)
    }
}

impl Formatter for Escapes {
    /// Writes [`Bytes`]: a string, and not a list of numbers.
    fn write_byte_array<W: ?Sized + io::Write>(
        &mut self,
        writer: &mut W,
        value: &[u8],
    ) -> io::Result<()> {
        self.begin_string(writer)?;
        for chunk in value.utf8_chunks() {
            self.write_text(writer, chunk.valid())?;
            for byte in chunk.invalid() {
                match self {
                    Self::Stored => writer.write_all(&[*byte])?,
                    Self::Html | Self::Lines => writer.write_all(b"\\ufffd")?,
                }
            }
        }
        self.end_string(writer)
    }

    fn write_string_fragment<W: ?Sized + io::Write>(
        &mut self,
        writer: &mut W,
        fragment: &str,
    ) -> io::Result<()> {
        let mut rest = fragment;
        while let Some(at) = rest.find(self.of_text()) {
            let (plain, special) = rest.split_at(at);
            writer.write_all(plain.as_bytes())?;
            let mut chars = special.chars();
            if let Some(c) = chars.next() {
                write!(writer, "\\u{:04x}", u32::from(c))?;
            }
            rest = chars.as_str();
        }
        CompactFormatter.write_string_fragment(writer, rest)
    }

    fn write_char_escape<W: ?Sized + io::Write>(
        &mut self,
        writer: &mut W,
        escape: CharEscape,
    ) -> io::Result<()> {
        match (*self, escape) {
            (Self::Stored, CharEscape::Backspace) => writer.write_all(b"\\u0008"),
            (Self::Stored, CharEscape::FormFeed) => writer.write_all(b"\\u000c"),
            (_, escape) => CompactFormatter.write_char_escape(writer, escape),
        }
    }

    fn write_f64<W: ?Sized + io::Write>(&mut self, writer: &mut W, value: f64) -> io::Result<()> {
        writer.write_all(number::text(value).as_bytes())
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used)]

    use super::*;

    #[test]
    fn an_answer_escapes_what_ends_an_element() {
        let answer = to_html_safe(&["</script>&\u{2029}\n"]).unwrap();
        assert_eq!(
            String::from_utf8(answer).unwrap(),
            r#"["\u003c/script\u003e\u0026\u2029\n"]"#
        );
    }
}
