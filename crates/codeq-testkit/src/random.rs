//! Inputs that nobody has written down.

use std::hash::{BuildHasher, RandomState};

/// The seed of a comparison that is to be repeated.
pub(crate) const SEED: &str = "CODEQ_SEED";

/// Returns the number in an environment variable, if it is set.
pub(crate) fn setting(name: &str) -> Option<u64> {
    let text = std::env::var(name).ok()?;
    let value = text.parse();
    Some(value.unwrap_or_else(|_| panic!("{name} is {text:?}, and no number")))
}

/// A source of random inputs. The same seed gives the same ones, on every machine.
#[derive(Clone, Debug)]
pub struct Random(u64);

impl Random {
    /// Returns the source with a seed.
    pub const fn seeded(seed: u64) -> Self {
        Self(seed)
    }

    /// Returns the source that a comparison uses: with the seed in `CODEQ_SEED`, or with another
    /// one each time. It prints the seed, which the test shows when it fails.
    #[expect(clippy::print_stderr, reason = "a test shows its output when it fails")]
    pub fn fresh() -> Self {
        let seed = setting(SEED).unwrap_or_else(Self::fresh_seed);
        eprintln!("{SEED}={seed}");
        Self(seed)
    }

    fn fresh_seed() -> u64 {
        RandomState::new().hash_one(0)
    }

    /// Returns any number.
    pub fn number(&mut self) -> u64 {
        // SplitMix64.
        self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut mixed = self.0;
        mixed = (mixed ^ (mixed >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        mixed = (mixed ^ (mixed >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        mixed ^ (mixed >> 31)
    }

    /// Returns any number, as often a small one as a large one.
    pub fn size(&mut self) -> u64 {
        let bits = self.below(65);
        if bits == 0 {
            0
        } else {
            self.number() >> (64 - bits)
        }
    }

    /// Returns a number from 0 up to and without `end`, which is not 0.
    pub fn below(&mut self, end: usize) -> usize {
        usize::try_from(self.number() % end.max(1) as u64).unwrap_or_default()
    }

    /// Returns a number in the range, with both ends.
    pub fn between(&mut self, least: i64, most: i64) -> i64 {
        let choices = most.abs_diff(least).saturating_add(1);
        least.wrapping_add_unsigned(self.number() % choices)
    }

    /// Returns true once in `n` times.
    pub fn one_in(&mut self, n: usize) -> bool {
        self.below(n) == 0
    }

    /// Returns one of the choices.
    pub fn pick<T: Copy>(&mut self, choices: &[T]) -> T {
        choices[self.below(choices.len())]
    }

    /// Returns bytes of any value.
    pub fn bytes(&mut self, length: usize) -> Vec<u8> {
        std::iter::repeat_with(|| self.number().to_le_bytes()[0])
            .take(length)
            .collect()
    }

    /// Returns up to `most` of the pieces in a row.
    pub fn text(&mut self, pieces: &[&str], most: usize) -> String {
        let count = self.below(most + 1);
        std::iter::repeat_with(|| self.pick(pieces))
            .take(count)
            .collect()
    }

    /// Returns the text with a small mistake in it: a byte that is missing, is there twice or is
    /// another one. The result need not be UTF-8.
    pub fn with_mistake(&mut self, text: &[u8]) -> Vec<u8> {
        let mut out = text.to_vec();
        if out.is_empty() {
            return self.bytes(1);
        }
        let at = self.below(out.len());
        match self.below(4) {
            0 => drop(out.remove(at)),
            1 => out.insert(at, out[at]),
            2 => out[at] = self.number().to_le_bytes()[0],
            _ => out.insert(at, self.pick(b"\"\\{}[],:0 -+.eTZu\n\x00\xff")),
        }
        out
    }

    /// Returns a JSON value as somebody could write it, with white space, escapes and numbers of
    /// every form, nested at most `depth` times.
    pub fn json(&mut self, depth: usize) -> String {
        let mut out = String::new();
        self.write_json(depth, &mut out);
        out
    }

    fn write_json(&mut self, depth: usize, out: &mut String) {
        out.push_str(self.pick(SPACES));
        match self.below(if depth == 0 { 5 } else { 8 }) {
            0 => out.push_str(self.pick(&["true", "false", "null"])),
            1 | 2 => self.write_json_number(out),
            3 | 4 => self.write_json_text(out),
            5 => self.write_json_items(depth - 1, ['[', ']'], out),
            _ => self.write_json_items(depth - 1, ['{', '}'], out),
        }
        out.push_str(self.pick(SPACES));
    }

    fn write_json_items(&mut self, depth: usize, ends: [char; 2], out: &mut String) {
        out.push(ends[0]);
        for i in 0..self.below(5) {
            if i > 0 {
                out.push(',');
            }
            if ends[0] == '{' {
                out.push_str(self.pick(SPACES));
                self.write_json_text(out);
                out.push_str(self.pick(SPACES));
                out.push(':');
            }
            self.write_json(depth, out);
        }
        out.push_str(self.pick(SPACES));
        out.push(ends[1]);
    }

    fn write_json_number(&mut self, out: &mut String) {
        out.push_str(self.pick(&["", "", "-"]));
        out.push_str(&self.size().to_string());
        if self.one_in(3) {
            out.push('.');
            out.push_str(&self.size().to_string());
        }
        if self.one_in(4) {
            out.push_str(self.pick(&["e", "E", "e+", "e-", "E+", "E-"]));
            out.push_str(&self.below(500).to_string());
        }
    }

    fn write_json_text(&mut self, out: &mut String) {
        out.push('"');
        out.push_str(&self.text(JSON_PIECES, 6));
        if self.one_in(3) {
            let code = u32::try_from(self.below(0x11_0000)).unwrap_or_default();
            out.extend(char::from_u32(code).filter(|c| *c >= ' ' && !matches!(c, '"' | '\\')));
        }
        if self.one_in(3) {
            out.push_str(&format!("\\u{:04x}", self.below(0x1_0000)));
        }
        out.push('"');
    }

    /// Returns `other` once in forty times, and `usual` otherwise.
    pub fn usually<T>(&mut self, usual: T, other: T) -> T {
        if self.one_in(40) { other } else { usual }
    }

    /// Returns an RFC 3339 time, which now and then is out of its bounds or has a mistake.
    pub fn time(&mut self) -> String {
        let (first, last) = self.pick(&[(0, 9999), (1900, 2100), (2020, 2030)]);
        let year = self.between(first, last);
        let [month, day] = [(1, 12, 13), (1, 28, 32)].map(|bounds| self.part(bounds));
        let [hour, minute, second] =
            [(0, 23, 24), (0, 59, 60), (0, 59, 60)].map(|bounds| self.part(bounds));
        let middle = self.usually("T", "t");
        let mut text =
            format!("{year:04}-{month:02}-{day:02}{middle}{hour:02}:{minute:02}:{second:02}");
        if self.one_in(2) {
            text.push_str(self.usually(".", ","));
            for _ in 0..=self.below(9) + self.usually(0, 20) {
                text.push(self.pick(&['0', '0', '1', '5', '9']));
            }
        }
        if self.one_in(3) {
            text.push_str(self.usually("Z", "z"));
        } else {
            let (sign, hours, minutes) = (
                self.pick(&['+', '-']),
                self.part((0, 23, 25)),
                self.part((0, 59, 61)),
            );
            text.push_str(&format!("{sign}{hours:02}:{minutes:02}"));
        }
        text
    }

    /// Returns a number between the first two bounds, and now and then one up to the third.
    fn part(&mut self, (least, most, beyond): (i64, i64, i64)) -> i64 {
        let most = self.usually(most, beyond);
        self.between(least, most)
    }
}

/// What JSON may have between its tokens.
const SPACES: &[&str] = &["", "", "", "", "", "", " ", "\n", "\t", "\r\n", "  "];

/// What a JSON text may hold: letters, what has an escape, and what the writers of the two servers
/// treat in a way of their own.
const JSON_PIECES: &[&str] = &[
    "a",
    "b",
    "key",
    "Z",
    "0",
    " ",
    "/",
    "\\/",
    "\\\"",
    "\\\\",
    "\\b",
    "\\f",
    "\\n",
    "\\r",
    "\\t",
    "\\u0000",
    "\\u001f",
    "\\u007f",
    "<",
    ">",
    "&",
    "\\u003c",
    "\u{7f}",
    "\u{80}",
    "é",
    "\\u00E9",
    "ß",
    "\u{2028}",
    "\\u2029",
    "\u{feff}",
    "\u{fffd}",
    "日本",
    "😀",
    "\\ud83d\\ude00",
    "\\ud83d",
    "\\ude00",
    "\\uD83D\\u0041",
    "\\ud83d\\ud83d\\ude00",
];
