//! Times are read and written as the Go server reads and writes them.

#![allow(clippy::unwrap_used)]

use codeq_encoding::WallTime;
use codeq_testkit::{Answer, Oracle, Question, answer, vectors};
use jiff::SignedDuration;
use jiff::civil::date;
use jiff::tz::Offset;

/// Why the texts of refusals are not compared here.
const NO_TEXT: &str = "each route has a text of its own, and compares it";

fn parts(time: Option<WallTime>) -> Answer {
    /// The nanoseconds of a second.
    const SECOND: i128 = 1_000_000_000;
    let Some(time) = time else {
        // Each route has a message of its own.
        return Answer::refused("");
    };
    let nanos = time.since_epoch().as_nanos();
    answer![
        nanos.div_euclid(SECOND).to_string(),
        nanos.rem_euclid(SECOND).to_string(),
        time.offset_seconds()
    ]
}

fn parse(question: &Question) -> Answer {
    let text = str::from_utf8(question.bytes(0));
    parts(text.ok().and_then(|text| text.parse().ok()))
}

fn read_json(question: &Question) -> Answer {
    // A record of the Go server has the year 1 where there is no time.
    let none = || "0001-01-01T00:00:00Z".parse().ok();
    match serde_json::from_slice::<Option<WallTime>>(question.bytes(0)) {
        Ok(time) => parts(time.or_else(none)),
        Err(_) => parts(None),
    }
}

fn write_json(question: &Question) -> Answer {
    let (seconds, nanos, offset): (i64, i32, i32) =
        (question.number(0), question.number(1), question.number(2));
    let since = SignedDuration::new(seconds + i64::from(offset), nanos);
    let Ok(local) = date(1970, 1, 1).at(0, 0, 0, 0).checked_add(since) else {
        // No time can hold the year 10000, so none is written.
        return Answer::refused("");
    };
    let time = WallTime::new(local, Offset::from_seconds(offset).unwrap());
    serde_json::to_string(&time).map_or_else(|_| Answer::refused(""), |text| answer![text])
}

#[test]
fn a_time_is_read_as_it_always_was() {
    let times = vectors("times").codes_only(NO_TEXT);
    times.check("time.parse", parse);
    times.check("time.read_json", read_json);
    times.check("time.read_stored", read_json);
}

#[test]
fn a_time_is_written_as_it_always_was() {
    let times = vectors("times").codes_only(NO_TEXT);
    times.check("time.write_json", write_json);
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-encoding -- --ignored"]
fn any_time_is_read_as_it_always_was() {
    let mut oracle = Oracle::start().codes_only(NO_TEXT);
    oracle.compare(1_000_000, parse, |random| {
        let text = random.time();
        if random.one_in(8) {
            return Question::new("time.parse", [random.with_mistake(text.as_bytes())]);
        }
        Question::new("time.parse", [text])
    });
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-encoding -- --ignored"]
fn any_time_is_written_as_it_always_was() {
    /// The first and the last second of the years 0 and 9999.
    const YEARS: (i64, i64) = (-62_167_219_200, 253_402_300_799);
    let mut oracle = Oracle::start().codes_only(NO_TEXT);
    oracle.compare(1_000_000, write_json, |random| {
        let seconds = match random.below(4) {
            0 => random.between(YEARS.0 - 100_000, YEARS.1 + 100_000),
            1 => random.pick(&[YEARS.0, YEARS.1]) + random.between(-100_000, 100_000),
            _ => random.between(0, 4_000_000_000),
        };
        let digits = random.pick(&[1, 1000, 1_000_000, 500_000_000]);
        let nanos = random.between(0, 999_999_999 / digits) * digits;
        let offset = match random.below(3) {
            0 => 0,
            1 => 60 * random.between(-1500, 1500),
            _ => random.between(-90_000, 90_000),
        };
        let parts = [seconds, nanos, offset].map(|part| part.to_string());
        Question::new("time.write_json", parts)
    });
}
