//! JSON is written as the Go server writes it.

#![allow(clippy::unwrap_used)]

use codeq_encoding::json::{Bytes, canonical, from_stored, to_event, to_html_safe, to_stored};
use codeq_testkit::{Answer, Oracle, Question, answer, vectors};
use serde::{Deserialize, Serialize};

/// What a client gets for a payload that is no JSON value.
const INVALID_REQUEST: &str = "invalid_request";

/// Why the texts of refusals are not compared here.
const NO_TEXT: &str = "the handlers have the text, and compare it";

fn payload(question: &Question) -> Answer {
    let given = question.bytes(0);
    if given.is_empty() {
        // The handler stores null for a payload that is not there.
        return answer!["null"];
    }
    canonical(given).map_or_else(|_| Answer::refused(INVALID_REQUEST), |text| answer![text])
}

/// The text in an answer of the API, in the store, and in the body of a callback.
fn text(question: &Question) -> Answer {
    let text = Bytes::from(question.bytes(0));
    if let Ok(text) = str::from_utf8(question.bytes(0)) {
        assert_eq!(written(&text), written(&Bytes::from(text)));
    }
    written(&text)
}

fn written(text: &impl Serialize) -> Answer {
    answer![
        to_html_safe(text).unwrap_or_default(),
        to_stored(text).unwrap_or_default(),
        to_event(text).unwrap_or_default()
    ]
}

fn number(question: &Question) -> Answer {
    answer![to_html_safe(&question.number::<f64>(0)).unwrap_or_default()]
}

#[test]
fn a_payload_is_stored_as_it_always_was() {
    let payloads = vectors("canonical-json").codes_only(NO_TEXT);
    payloads.check("json.payload", payload);
}

#[test]
fn a_text_is_escaped_as_it_always_was() {
    vectors("canonical-json").check("json.text", text);
}

#[test]
fn a_stored_text_has_the_bytes_that_came() {
    for (question, _) in vectors("canonical-json").cases("json.text") {
        let text = Bytes::from(question.bytes(0));
        let stored = to_stored(&text).unwrap();
        assert_eq!(from_stored::<Bytes>(&stored).unwrap(), text);
    }
}

/// The part of a stored task that can hold any bytes.
#[derive(Default, Deserialize, Serialize)]
struct WithPayload {
    #[serde(default)]
    payload: Bytes,
}

/// What the store and a client get for the payload of a task that was read.
fn payload_read(record: &[u8]) -> Option<[Vec<u8>; 2]> {
    let task: Option<WithPayload> = from_stored(record).ok()?;
    let task = task.unwrap_or_default();
    let field = |record: Vec<u8>| record[1..record.len() - 1].to_vec();
    Some([to_html_safe(&task), to_stored(&task)].map(|record| field(record.unwrap())))
}

/// An escape that is half of a pair is U+FFFD, and bytes that are no UTF-8 stay.
#[test]
fn a_stored_payload_is_read_as_it_always_was() {
    let records = vectors("records");
    let mut halves = 0;
    for (question, go) in records.cases("record.task") {
        let Answer::Results(written) = go else {
            continue;
        };
        halves += usize::from(question.bytes(0).windows(3).any(|part| part == b"\\ud"));
        for (written, read) in written.iter().zip(payload_read(question.bytes(0)).unwrap()) {
            let is_there = written.windows(read.len()).any(|part| part == read);
            assert!(is_there, "{question:?} is read as {}", read.escape_ascii());
        }
    }
    assert!(halves > 8, "{halves} records have half of a pair");
}

/// The digits of a number in a result stay, and the fields get the order of a payload. How deep a
/// result may be nested is for the handler to say.
#[test]
fn a_result_is_written_like_a_payload() {
    let why = "the stream keeps the bytes of a result that are no UTF-8, so its type has to";
    let results = vectors("canonical-json").only(why, Question::is_text);
    let cases = results.cases("json.result_grpc");
    for (question, go) in cases.filter(|(question, _)| !question.bytes(0).is_empty()) {
        let Answer::Results(written) = go else {
            continue;
        };
        let result = canonical(question.bytes(0)).unwrap();
        let record = String::from_utf8_lossy(&written[0]);
        let is_there = match result.as_str() {
            // The record has no field for a result without one.
            "{}" | "null" => !record.contains("\"result\""),
            _ => record.contains(&format!("\"result\":{result}")),
        };
        assert!(is_there, "{question:?} is {record}, and not with {result}");
    }
}

#[test]
fn a_number_has_the_digits_it_always_had() {
    vectors("canonical-json").check("json.number", number);
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-encoding -- --ignored"]
fn any_payload_is_stored_as_it_always_was() {
    let mut oracle = Oracle::start().codes_only(NO_TEXT);
    oracle.compare(1_000_000, payload, |random| {
        let text = random.json(4).into_bytes();
        let broken = random.one_in(4);
        let text = if broken {
            random.with_mistake(&text)
        } else {
            text
        };
        Question::new("json.payload", [text])
    });
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-encoding -- --ignored"]
fn any_character_is_escaped_as_it_always_was() {
    let mut characters = ('\0'..=char::MAX).cycle();
    Oracle::start().compare(0x11_0000, text, |_| {
        let text: String = characters.by_ref().take(2).collect();
        Question::new("json.text", [text])
    });
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-encoding -- --ignored"]
fn any_bytes_are_escaped_as_they_always_were() {
    Oracle::start().compare(300_000, text, |random| {
        let length = random.below(12);
        let parts = [
            &b"\xff"[..],
            b"\xe2\x80",
            b"\xe2\x80\xa8",
            b"<",
            b"\"",
            b"\x00",
            b"a",
        ];
        let text = match random.one_in(2) {
            true => random.bytes(length),
            false => (0..length)
                .flat_map(|_| random.pick(&parts).to_vec())
                .collect(),
        };
        Question::new("json.text", [text])
    });
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-encoding -- --ignored"]
fn any_number_has_the_digits_it_always_had() {
    Oracle::start().compare(300_000, number, |random| {
        let whole = random.between(-1_000_000, 1_000_000) as f64;
        let bits = f64::from_bits(random.number());
        let number = match random.below(4) {
            0 => whole / 1000.0,
            1 => whole * 10f64.powi(random.below(40) as i32 - 20),
            // Half of the distance of two numbers with as many digits as it takes.
            2 => random.number() as f64 / 2f64.powi(random.below(64) as i32),
            _ if bits.is_finite() => bits,
            _ => whole,
        };
        Question::new("json.number", [number.to_string()])
    });
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-encoding -- --ignored"]
fn any_stored_payload_is_read_as_it_always_was() {
    let parts = [
        &b"\\ud83d"[..],
        b"\\uDE00",
        b"\\ud83d\\ude00",
        b"\\udc00",
        b"\\u0041",
        b"\\\\",
        b"\\n",
        b"\\\"",
        b"ud83d",
        b"\xed\xa0\xbd",
        b"\xed\xb8\x80",
        b"\xf0\x9f\x98\x80",
        b"\xff",
        b"a",
    ];
    let whole = |payload: Vec<u8>| {
        let rest = br#""status":"","createdAt":"0001-01-01T00:00:00Z","updatedAt":"0001-01-01T00:00:00Z"}"#;
        [br#"{"id":"","command":"""#, &payload[..], rest].join(&b","[..])
    };
    let payload = |question: &Question| {
        let [answer, stored] = payload_read(question.bytes(0)).unwrap();
        answer![whole(answer), whole(stored)]
    };
    Oracle::start().compare(300_000, payload, |random| {
        let length = random.below(8);
        let text = (0..length).flat_map(|_| random.pick(&parts).to_vec());
        let record = [&br#"{"payload":""#[..], &text.collect::<Vec<_>>(), br#""}"#].concat();
        Question::new("record.task", [record])
    });
}
