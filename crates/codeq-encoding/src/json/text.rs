//! Reading a JSON string.

/// What stands for a byte or a code that is no character.
const UNKNOWN: char = char::REPLACEMENT_CHARACTER;

/// Reads the string at the start of `text`, and returns what comes after it. Returns none when
/// there is no string, or when it does not end.
pub(super) fn read(text: &[u8]) -> Option<(String, &[u8])> {
    let mut rest = text.strip_prefix(b"\"")?;
    let mut out = String::new();
    loop {
        let end = rest
            .iter()
            .position(|c| matches!(c, b'"' | b'\\' | 0..0x20))?;
        let (plain, special) = rest.split_at(end);
        push(plain, &mut out);
        rest = match special {
            [b'"', rest @ ..] => return Some((out, rest)),
            [b'\\', b'u', rest @ ..] => escaped(rest, &mut out)?,
            [b'\\', c, rest @ ..] => {
                out.push(named(*c)?);
                rest
            }
            _ => return None,
        };
    }
}

/// Appends bytes, each one that is no part of a character as [`UNKNOWN`].
fn push(bytes: &[u8], out: &mut String) {
    for chunk in bytes.utf8_chunks() {
        out.push_str(chunk.valid());
        out.extend(chunk.invalid().iter().map(|_| UNKNOWN));
    }
}

/// Returns the character of an escape with one letter.
const fn named(letter: u8) -> Option<char> {
    Some(match letter {
        b'"' => '"',
        b'\\' => '\\',
        b'/' => '/',
        b'b' => '\u{8}',
        b'f' => '\u{c}',
        b'n' => '\n',
        b'r' => '\r',
        b't' => '\t',
        _ => return None,
    })
}

/// Appends the character whose four digits come next, which can be the first half of a pair, and
/// returns what comes after it.
fn escaped<'a>(text: &'a [u8], out: &mut String) -> Option<&'a [u8]> {
    let (first, rest) = code(text)?;
    if let Some(c) = char::from_u32(first) {
        out.push(c);
        return Some(rest);
    }
    let second = rest.strip_prefix(b"\\u").and_then(code);
    if let (0xd800..0xdc00, Some((second @ 0xdc00..0xe000, rest))) = (first, second) {
        let pair = 0x1_0000 + ((first - 0xd800) << 10) + (second - 0xdc00);
        out.push(char::from_u32(pair).unwrap_or(UNKNOWN));
        return Some(rest);
    }
    // What follows is read on its own, also when it is an escape.
    out.push(UNKNOWN);
    Some(rest)
}

/// Reads four hexadecimal digits.
fn code(text: &[u8]) -> Option<(u32, &[u8])> {
    let (digits, rest) = text.split_at_checked(4)?;
    let digit = |code: u32, c: &u8| Some(code * 16 + char::from(*c).to_digit(16)?);
    Some((digits.iter().try_fold(0, digit)?, rest))
}
