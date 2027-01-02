//! The stored form of a payload.

use std::collections::{BTreeMap, btree_map};
use std::slice;

use serde_json::value::RawValue;

use super::text;

/// How deep the values of a payload may be nested.
const MAX_DEPTH: usize = 10_000;

/// A text that is not exactly one JSON value.
#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
#[error("not a JSON value")]
pub struct InvalidJson;

/// Returns the canonical form of one JSON value. Of equal keys in an object the last one counts.
///
/// Inside a string, each byte that is no part of a UTF-8 character and each half of a surrogate
/// pair becomes U+FFFD. Everywhere else such a byte is refused.
pub fn canonical(text: impl AsRef<[u8]>) -> Result<String, InvalidJson> {
    let text = text.as_ref();
    let mut reader = Reader {
        rest: text,
        nodes: Vec::new(),
        open: Vec::new(),
    };
    let root = reader.value()?;
    reader.skip_space();
    if !reader.rest.is_empty() {
        return Err(InvalidJson);
    }
    let mut out = String::with_capacity(text.len());
    write(&reader.nodes, root, &mut out);
    Ok(out)
}

/// The place of a value in [`Reader::nodes`].
///
/// The values of a payload lie in one list and name each other by their place. A payload can be
/// nested so deep that recursion, also that of dropping a tree, would exhaust the stack.
type Place = usize;

enum Node<'a> {
    /// A number, `true`, `false` or `null`, as it was written.
    Literal(&'a str),
    Text(String),
    List(Vec<Place>),
    Object(BTreeMap<String, Place>),
}

/// What is still to be written of a list or an object.
enum Rest<'n> {
    List(slice::Iter<'n, Place>),
    Object(btree_map::Iter<'n, String, Place>),
}

impl Rest<'_> {
    /// Writes what comes before the next value and returns its place, or writes the end.
    fn next(&mut self, out: &mut String) -> Option<Place> {
        // No value ends with an opening bracket.
        let separator = if out.ends_with(['[', '{']) { "" } else { "," };
        let place = match self {
            Self::List(items) => items.next().map(|place| (None, place)),
            Self::Object(fields) => fields.next().map(|(key, place)| (Some(key), place)),
        };
        let Some((key, &place)) = place else {
            out.push(if matches!(self, Self::List(_)) {
                ']'
            } else {
                '}'
            });
            return None;
        };
        out.push_str(separator);
        if let Some(key) = key {
            write_text(key, out);
            out.push(':');
        }
        Some(place)
    }
}

fn write(nodes: &[Node<'_>], root: Place, out: &mut String) {
    let mut open = Vec::new();
    let mut next = Some(root);
    loop {
        match next.map(|place| &nodes[place]) {
            Some(Node::Literal(text)) => out.push_str(text),
            Some(Node::Text(text)) => write_text(text, out),
            Some(Node::List(items)) => {
                out.push('[');
                open.push(Rest::List(items.iter()));
            }
            Some(Node::Object(fields)) => {
                out.push('{');
                open.push(Rest::Object(fields.iter()));
            }
            None => drop(open.pop()),
        }
        let Some(rest) = open.last_mut() else { return };
        next = rest.next(out);
    }
}

fn write_text(text: &str, out: &mut String) {
    out.push('"');
    for c in text.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\u{8}' => out.push_str("\\b"),
            '\u{c}' => out.push_str("\\f"),
            '\0'..='\x1f' | '<' | '>' | '&' | '\u{2028}' | '\u{2029}' => {
                out.push_str(&format!("\\u{:04x}", u32::from(c)));
            }
            _ => out.push(c),
        }
    }
    out.push('"');
}

/// A list or an object whose end was not read yet.
enum Open {
    List(Vec<Place>),
    /// The fields so far, and the key whose value comes next.
    Object(BTreeMap<String, Place>, String),
}

struct Reader<'a> {
    rest: &'a [u8],
    nodes: Vec<Node<'a>>,
    open: Vec<Open>,
}

impl<'a> Reader<'a> {
    /// Reads one value with everything in it.
    fn value(&mut self) -> Result<Place, InvalidJson> {
        loop {
            let Some(node) = self.begin()? else { continue };
            self.nodes.push(node);
            if let Some(root) = self.end(self.nodes.len() - 1)? {
                return Ok(root);
            }
        }
    }

    /// Reads a value without others in it, or opens a list or an object and returns none.
    fn begin(&mut self) -> Result<Option<Node<'a>>, InvalidJson> {
        self.skip_space();
        if matches!(self.rest, [b'[' | b'{', ..]) && self.open.len() == MAX_DEPTH {
            return Err(InvalidJson);
        }
        if self.take(b'[') {
            if self.take(b']') {
                return Ok(Some(Node::List(Vec::new())));
            }
            self.open.push(Open::List(Vec::new()));
        } else if self.take(b'{') {
            if self.take(b'}') {
                return Ok(Some(Node::Object(BTreeMap::new())));
            }
            let key = self.key()?;
            self.open.push(Open::Object(BTreeMap::new(), key));
        } else if self.rest.starts_with(b"\"") {
            return self.text().map(|text| Some(Node::Text(text)));
        } else {
            return self.literal().map(Some);
        }
        Ok(None)
    }

    /// Puts a value where it belongs, and closes what ends after it. Returns the outermost value
    /// once it is complete.
    fn end(&mut self, mut place: Place) -> Result<Option<Place>, InvalidJson> {
        while let Some(open) = self.open.pop() {
            let node = match open {
                Open::List(mut items) => {
                    items.push(place);
                    if self.take(b',') {
                        self.open.push(Open::List(items));
                        return Ok(None);
                    }
                    self.expect(b']')?;
                    Node::List(items)
                }
                Open::Object(mut fields, key) => {
                    fields.insert(key, place);
                    if self.take(b',') {
                        let key = self.key()?;
                        self.open.push(Open::Object(fields, key));
                        return Ok(None);
                    }
                    self.expect(b'}')?;
                    Node::Object(fields)
                }
            };
            self.nodes.push(node);
            place = self.nodes.len() - 1;
        }
        Ok(Some(place))
    }

    fn skip_space(&mut self) {
        while let [b' ' | b'\t' | b'\n' | b'\r', rest @ ..] = self.rest {
            self.rest = rest;
        }
    }

    /// Takes `token` if it comes next.
    fn take(&mut self, token: u8) -> bool {
        self.skip_space();
        let Some(rest) = self.rest.strip_prefix(&[token]) else {
            return false;
        };
        self.rest = rest;
        true
    }

    fn expect(&mut self, token: u8) -> Result<(), InvalidJson> {
        if self.take(token) {
            Ok(())
        } else {
            Err(InvalidJson)
        }
    }

    fn key(&mut self) -> Result<String, InvalidJson> {
        self.skip_space();
        let key = self.text()?;
        self.expect(b':')?;
        Ok(key)
    }

    /// Takes the string whose opening quote comes next.
    fn text(&mut self) -> Result<String, InvalidJson> {
        let (text, rest) = text::read(self.rest).ok_or(InvalidJson)?;
        self.rest = rest;
        Ok(text)
    }

    /// Takes a number, `true`, `false` or `null`.
    fn literal(&mut self) -> Result<Node<'a>, InvalidJson> {
        let end = self
            .rest
            .iter()
            .position(|c| !(c.is_ascii_alphanumeric() || matches!(c, b'+' | b'-' | b'.')))
            .unwrap_or(self.rest.len());
        let (text, rest) = self.rest.split_at(end);
        // Checks the grammar only, and does not convert the number.
        let literal: &RawValue = serde_json::from_slice(text).map_err(|_| InvalidJson)?;
        self.rest = rest;
        Ok(Node::Literal(literal.get()))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_payload_keeps_its_numbers_and_sorts_its_keys() {
        for (text, expected) in [
            (
                r#" { "b" : 1.10 , "a":12345678901234567890 } "#,
                r#"{"a":12345678901234567890,"b":1.10}"#,
            ),
            (r#"{"a":1,"a":2}"#, r#"{"a":2}"#),
            (r#"[1e5,-0,null,true,[],{}]"#, r#"[1e5,-0,null,true,[],{}]"#),
            (r#""<b>&\u2028\/é""#, r#""\u003cb\u003e\u0026\u2028/é""#),
            (r#""\b\f\n\r\t\u0001\"\\""#, r#""\b\f\n\r\t\u0001\"\\""#),
        ] {
            assert_eq!(canonical(text).as_deref(), Ok(expected));
        }
    }

    #[test]
    fn anything_but_one_value_is_refused() {
        for text in [
            "", " ", "1 2", "{", "[1,]", "{\"a\"}", "01", "nul", "+1", "'a'", "{1:2}", "\"a",
        ] {
            assert_eq!(canonical(text), Err(InvalidJson), "{text}");
        }
    }

    #[test]
    fn a_payload_may_be_nested_ten_thousand_times() {
        let nested = |depth| "[".repeat(depth) + &"]".repeat(depth);
        assert_eq!(canonical(nested(MAX_DEPTH)), Ok(nested(MAX_DEPTH)));
        assert_eq!(canonical(nested(MAX_DEPTH + 1)), Err(InvalidJson));
    }
}
