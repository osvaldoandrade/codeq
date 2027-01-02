//! A text of a record that may be no UTF-8.

use std::fmt;

use serde::de::{Error, Visitor};
use serde::{Deserialize, Deserializer, Serialize, Serializer};

/// A text in a record, such as a payload, which can hold bytes that are no part of a character.
///
/// A client can send such bytes, and the store keeps them as they came. [`to_stored`] writes them
/// as they are, and [`from_stored`] gives them back. [`to_html_safe`] and [`to_event`] write
/// `\ufffd` in the place of each.
///
/// A record has to be read with [`from_stored`]: `serde_json` alone makes three bytes of an escape
/// like `\ud83d`, which stands for U+FFFD.
///
/// [`from_stored`]: super::from_stored
/// [`to_stored`]: super::to_stored
/// [`to_html_safe`]: super::to_html_safe
/// [`to_event`]: super::to_event
#[derive(Clone, Debug, Default, PartialEq, Eq, Hash)]
pub struct Bytes(Vec<u8>);

impl Bytes {
    /// Returns the bytes.
    pub fn as_slice(&self) -> &[u8] {
        &self.0
    }
}

impl<T: Into<Vec<u8>>> From<T> for Bytes {
    fn from(bytes: T) -> Self {
        Self(bytes.into())
    }
}

impl Serialize for Bytes {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_bytes(&self.0)
    }
}

impl<'de> Deserialize<'de> for Bytes {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct Text;

        impl Visitor<'_> for Text {
            type Value = Bytes;

            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a string")
            }

            fn visit_str<E: Error>(self, text: &str) -> Result<Bytes, E> {
                Ok(text.into())
            }

            fn visit_bytes<E: Error>(self, text: &[u8]) -> Result<Bytes, E> {
                Ok(text.into())
            }
        }

        deserializer.deserialize_bytes(Text)
    }
}
