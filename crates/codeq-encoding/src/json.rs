//! JSON as codeQ stores and sends it.
//!
//! [`canonical`] is the stored form of a payload: no white space, sorted keys, numbers as they
//! were written. [`to_html_safe`] writes an answer of the API. Both escape `<`, `>` and `&`, and
//! the line separators U+2028 and U+2029, as the answers always did.

use std::collections::BTreeMap;
use std::io;

use serde::Serialize;
use serde_json::ser::{CompactFormatter, Formatter};

/// How deep the values of a payload may be nested.
const MAX_DEPTH: usize = 10_000;

/// A text that is not exactly one JSON value.
#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
#[error("not a JSON value")]
pub struct InvalidJson;

/// Returns the canonical form of one JSON value. Of equal keys in an object the last one counts.
pub fn canonical(text: &str) -> Result<String, InvalidJson> {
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

/// Returns `value` as JSON in which no text can end an HTML element.
pub fn to_html_safe(value: &impl Serialize) -> serde_json::Result<Vec<u8>> {
    let mut out = Vec::with_capacity(512);
    value.serialize(&mut serde_json::Serializer::with_formatter(
        &mut out, HtmlSafe,
    ))?;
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

/// What is still to be written, the next one last.
enum Step<'n> {
    Value(Place),
    Key(&'n str),
    Raw(char),
}

fn write(nodes: &[Node<'_>], root: Place, out: &mut String) {
    let mut steps = vec![Step::Value(root)];
    while let Some(step) = steps.pop() {
        let node = match step {
            Step::Raw(c) => {
                out.push(c);
                continue;
            }
            Step::Key(key) => {
                write_text(key, out);
                out.push(':');
                continue;
            }
            Step::Value(place) => &nodes[place],
        };
        match node {
            Node::Literal(text) => out.push_str(text),
            Node::Text(text) => write_text(text, out),
            Node::List(items) => {
                out.push('[');
                steps.push(Step::Raw(']'));
                for (i, &item) in items.iter().enumerate().rev() {
                    steps.push(Step::Value(item));
                    if i > 0 {
                        steps.push(Step::Raw(','));
                    }
                }
            }
            Node::Object(fields) => {
                out.push('{');
                steps.push(Step::Raw('}'));
                for (i, (key, &value)) in fields.iter().enumerate().rev() {
                    steps.push(Step::Value(value));
                    steps.push(Step::Key(key));
                    if i > 0 {
                        steps.push(Step::Raw(','));
                    }
                }
            }
        }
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
    rest: &'a str,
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
        if self.rest.starts_with(['[', '{']) && self.open.len() == MAX_DEPTH {
            return Err(InvalidJson);
        }
        if self.take('[') {
            if self.take(']') {
                return Ok(Some(Node::List(Vec::new())));
            }
            self.open.push(Open::List(Vec::new()));
        } else if self.take('{') {
            if self.take('}') {
                return Ok(Some(Node::Object(BTreeMap::new())));
            }
            let key = self.key()?;
            self.open.push(Open::Object(BTreeMap::new(), key));
        } else if self.rest.starts_with('"') {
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
                    if self.take(',') {
                        self.open.push(Open::List(items));
                        return Ok(None);
                    }
                    self.expect(']')?;
                    Node::List(items)
                }
                Open::Object(mut fields, key) => {
                    fields.insert(key, place);
                    if self.take(',') {
                        let key = self.key()?;
                        self.open.push(Open::Object(fields, key));
                        return Ok(None);
                    }
                    self.expect('}')?;
                    Node::Object(fields)
                }
            };
            self.nodes.push(node);
            place = self.nodes.len() - 1;
        }
        Ok(Some(place))
    }

    fn skip_space(&mut self) {
        self.rest = self.rest.trim_start_matches([' ', '\t', '\n', '\r']);
    }

    /// Takes `token` if it comes next.
    fn take(&mut self, token: char) -> bool {
        self.skip_space();
        let Some(rest) = self.rest.strip_prefix(token) else {
            return false;
        };
        self.rest = rest;
        true
    }

    fn expect(&mut self, token: char) -> Result<(), InvalidJson> {
        if self.take(token) {
            Ok(())
        } else {
            Err(InvalidJson)
        }
    }

    fn key(&mut self) -> Result<String, InvalidJson> {
        self.skip_space();
        let key = self.text()?;
        self.expect(':')?;
        Ok(key)
    }

    /// Takes the text whose opening quote comes next.
    fn text(&mut self) -> Result<String, InvalidJson> {
        let mut parts = serde_json::Deserializer::from_str(self.rest).into_iter::<String>();
        let text = parts.next().and_then(Result::ok).ok_or(InvalidJson)?;
        self.rest = &self.rest[parts.byte_offset()..];
        Ok(text)
    }

    /// Takes a number, `true`, `false` or `null`.
    fn literal(&mut self) -> Result<Node<'a>, InvalidJson> {
        let end = self
            .rest
            .find(|c: char| !(c.is_ascii_alphanumeric() || matches!(c, '+' | '-' | '.')))
            .unwrap_or(self.rest.len());
        let (text, rest) = self.rest.split_at(end);
        // Checks the grammar only, and does not convert the number.
        serde_json::from_str::<&serde_json::value::RawValue>(text).map_err(|_| InvalidJson)?;
        self.rest = rest;
        Ok(Node::Literal(text))
    }
}

/// Escapes what could end an HTML element.
struct HtmlSafe;

impl Formatter for HtmlSafe {
    fn write_string_fragment<W: ?Sized + io::Write>(
        &mut self,
        writer: &mut W,
        fragment: &str,
    ) -> io::Result<()> {
        let mut rest = fragment;
        while let Some(at) = rest.find(['<', '>', '&', '\u{2028}', '\u{2029}']) {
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
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used)]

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
        assert_eq!(canonical(&nested(MAX_DEPTH)), Ok(nested(MAX_DEPTH)));
        assert_eq!(canonical(&nested(MAX_DEPTH + 1)), Err(InvalidJson));
    }

    #[test]
    fn an_answer_escapes_what_ends_an_element() {
        let answer = to_html_safe(&["</script>&\u{2029}\n"]).unwrap();
        assert_eq!(
            String::from_utf8(answer).unwrap(),
            r#"["\u003c/script\u003e\u0026\u2029\n"]"#
        );
    }
}
