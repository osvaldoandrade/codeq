//! What is asked, and what comes back.

use std::fmt;
use std::str::FromStr;

use serde::de::DeserializeOwned;

/// A question to an operation: its name, and its input as strings of bytes.
///
/// A number is written in decimal, a truth value as `true` or `false`, a time in RFC 3339, and
/// anything with parts as JSON.
#[derive(Clone, PartialEq, Eq, Hash)]
pub struct Question {
    operation: String,
    fields: Vec<Vec<u8>>,
}

impl Question {
    /// Returns the question to `operation` with these fields.
    pub fn new<F: Field>(operation: &str, fields: impl IntoIterator<Item = F>) -> Self {
        Self {
            operation: operation.to_owned(),
            fields: fields.into_iter().map(|field| field.bytes()).collect(),
        }
    }

    /// Returns the name of the operation.
    pub fn operation(&self) -> &str {
        &self.operation
    }

    /// Returns how many fields there are.
    pub const fn len(&self) -> usize {
        self.fields.len()
    }

    /// Reports whether the question has no fields.
    pub const fn is_empty(&self) -> bool {
        self.fields.is_empty()
    }

    /// Reports whether every field is UTF-8.
    pub fn is_text(&self) -> bool {
        self.fields
            .iter()
            .all(|field| std::str::from_utf8(field).is_ok())
    }

    /// Returns a field as it is.
    pub fn bytes(&self, i: usize) -> &[u8] {
        &self.fields[i]
    }

    /// Returns a field that is UTF-8, and fails the test for any other.
    pub fn text(&self, i: usize) -> &str {
        match std::str::from_utf8(&self.fields[i]) {
            Ok(text) => text,
            Err(_) => panic!("field {i} is no UTF-8: {self:?}"),
        }
    }

    /// Returns a field that holds a number, a truth value or anything else that is read from text.
    pub fn number<T: FromStr>(&self, i: usize) -> T {
        match self.text(i).parse() {
            Ok(value) => value,
            Err(_) => panic!("field {i} is no number of this kind: {self:?}"),
        }
    }

    /// Returns a field that holds JSON.
    pub fn json<T: DeserializeOwned>(&self, i: usize) -> T {
        match serde_json::from_slice(&self.fields[i]) {
            Ok(value) => value,
            Err(error) => panic!("field {i} does not hold that JSON, {error}: {self:?}"),
        }
    }

    pub(crate) fn fields(&self) -> &[Vec<u8>] {
        &self.fields
    }

    /// Returns the question with another value in a field.
    pub(crate) fn with(&self, i: usize, value: Vec<u8>) -> Self {
        let mut other = self.clone();
        other.fields[i] = value;
        other
    }
}

impl fmt::Debug for Question {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}({})", self.operation, Shown(&self.fields))
    }
}

/// What one of the two servers does with a question.
#[derive(Clone, PartialEq, Eq)]
pub enum Answer {
    /// The results, as strings of bytes like the fields of a [`Question`]. The macro
    /// [`answer!`](crate::answer) makes them.
    Results(Vec<Vec<u8>>),
    /// The server refuses the input.
    Refused {
        /// The error code a client gets, and empty for an error that no client gets as it is.
        code: String,
        /// What the client is told. A comparison of [codes only](crate::Vectors::codes_only) does
        /// not look at it, and not at the field.
        message: String,
        /// The field of the request that the error names, or empty.
        field: String,
    },
    /// The Go code panics. The Rust code never does; a closure returns this to say that the port
    /// does something else there on purpose.
    Panicked(String),
}

impl Answer {
    /// Returns the answer to an input that is refused with `code`.
    pub fn refused(code: impl Into<String>) -> Self {
        Self::told(code, "", "")
    }

    /// Returns a refusal with what the client is told, and the field of the request it names.
    pub fn told(
        code: impl Into<String>,
        message: impl Into<String>,
        field: impl Into<String>,
    ) -> Self {
        let (code, message, field) = (code.into(), message.into(), field.into());
        Self::Refused {
            code,
            message,
            field,
        }
    }

    /// Reports whether both say the same. The texts of refusals do not count when
    /// `checks_messages` is not set.
    pub(crate) fn agrees(&self, other: &Self, checks_messages: bool) -> bool {
        match (self, other) {
            (Self::Refused { code: one, .. }, Self::Refused { code: two, .. })
                if !checks_messages =>
            {
                one == two
            }
            (Self::Panicked(_), Self::Panicked(_)) => true,
            _ => self == other,
        }
    }
}

impl fmt::Debug for Answer {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Results(fields) => write!(f, "{}", Shown(fields)),
            Self::Refused {
                code,
                message,
                field,
            } => write!(f, "refused {code:?} {message:?} {field:?}"),
            Self::Panicked(text) => write!(f, "a panic: {text}"),
        }
    }
}

/// Fields for a person to read.
struct Shown<'a>(&'a [Vec<u8>]);

impl fmt::Display for Shown<'_> {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        /// How much of a field is shown.
        const ENOUGH: usize = 600;
        for (i, field) in self.0.iter().enumerate() {
            if i > 0 {
                f.write_str(", ")?;
            }
            let (start, rest) = field.split_at(field.len().min(ENOUGH));
            match std::str::from_utf8(start) {
                Ok(text) => write!(f, "{text:?}")?,
                Err(_) => write!(f, "b\"{}\"", start.escape_ascii())?,
            }
            if !rest.is_empty() {
                write!(f, " and {} bytes", rest.len())?;
            }
        }
        Ok(())
    }
}

/// What a field of a question or of an answer can be made of.
pub trait Field {
    /// Returns the bytes of the field.
    fn bytes(&self) -> Vec<u8>;
}

impl<T: Field + ?Sized> Field for &T {
    fn bytes(&self) -> Vec<u8> {
        (**self).bytes()
    }
}

impl Field for str {
    fn bytes(&self) -> Vec<u8> {
        self.into()
    }
}

impl Field for [u8] {
    fn bytes(&self) -> Vec<u8> {
        self.into()
    }
}

impl<const N: usize> Field for [u8; N] {
    fn bytes(&self) -> Vec<u8> {
        self.into()
    }
}

impl Field for Vec<u8> {
    fn bytes(&self) -> Vec<u8> {
        self.clone()
    }
}

macro_rules! written_as_text {
    ($($kind:ty),*) => {$(
        impl Field for $kind {
            fn bytes(&self) -> Vec<u8> {
                self.to_string().into_bytes()
            }
        }
    )*};
}

written_as_text!(
    String, bool, u8, u16, u32, u64, usize, i8, i16, i32, i64, isize
);

/// Makes the [`Answer::Results`](crate::Answer::Results) of values that are a
/// [`Field`](crate::Field), one for each field that the operation returns.
#[macro_export]
macro_rules! answer {
    ($($value:expr),* $(,)?) => {
        $crate::Answer::Results(vec![$($crate::Field::bytes(&$value)),*])
    };
}
