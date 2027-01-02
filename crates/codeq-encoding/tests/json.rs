//! JSON is written as the Go server writes it.

use codeq_encoding::json::{canonical, to_event, to_html_safe, to_stored};
use codeq_testkit::{Answer, Oracle, Question, answer, vectors};

/// What a client gets for a payload that is no JSON value.
const INVALID_REQUEST: &str = "invalid_request";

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
    let text = question.text(0);
    answer![
        to_html_safe(&text).unwrap_or_default(),
        to_stored(&text).unwrap_or_default(),
        to_event(&text).unwrap_or_default()
    ]
}

fn number(question: &Question) -> Answer {
    answer![to_html_safe(&question.number::<f64>(0)).unwrap_or_default()]
}

#[test]
fn a_payload_is_stored_as_it_always_was() {
    vectors("canonical-json").check("json.payload", payload);
}

#[test]
fn a_text_is_escaped_as_it_always_was() {
    let texts = vectors("canonical-json").only(Question::is_text);
    texts.check("json.text", text);
}

#[test]
fn a_number_has_the_digits_it_always_had() {
    vectors("canonical-json").check("json.number", number);
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-encoding -- --ignored"]
fn any_payload_is_stored_as_it_always_was() {
    Oracle::start().compare(1_000_000, payload, |random| {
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
