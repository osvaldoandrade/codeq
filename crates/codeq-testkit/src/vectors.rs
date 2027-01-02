//! The answers of the Go server to questions that somebody chose.

use std::path::Path;

use serde::Deserialize;

use crate::compare::{difference, exception, report};
use crate::{Answer, Question};

/// The cases of one subject.
#[derive(Debug)]
pub struct Vectors {
    subject: String,
    cases: Vec<(Question, Answer)>,
    checks_messages: bool,
}

/// Reads `port/vectors/<subject>.json`. A subject that is not there fails the test.
pub fn vectors(subject: &str) -> Vectors {
    let path = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../port/vectors")
        .join(subject)
        .with_extension("json");
    let stored: Stored = std::fs::read(&path)
        .map_err(|error| error.to_string())
        .and_then(|text| serde_json::from_slice(&text).map_err(|error| error.to_string()))
        .unwrap_or_else(|error| panic!("{}: {error}", path.display()));
    Vectors {
        subject: subject.to_owned(),
        cases: stored.cases.into_iter().map(Case::read).collect(),
        checks_messages: true,
    }
}

impl Vectors {
    /// Compares the codes of refusals only, and not their texts and the fields they name. `why`
    /// says who else compares them, or why the two servers may differ.
    #[must_use]
    pub fn codes_only(mut self, why: &str) -> Self {
        exception(
            &format!("{}: only the codes are compared", self.subject),
            why,
        );
        self.checks_messages = false;
        self
    }

    /// Leaves out the questions that are not `wanted`. `why` says what no client and no record
    /// brings. The output of the test has the number of cases that are left out.
    #[must_use]
    pub fn only(mut self, why: &str, wanted: impl Fn(&Question) -> bool) -> Self {
        let all = self.cases.len();
        self.cases.retain(|(question, _)| wanted(question));
        let left_out = all - self.cases.len();
        exception(
            &format!("{}: {left_out} of {all} cases are left out", self.subject),
            why,
        );
        self
    }

    /// Asks `answer` every question to `operation` and fails the test when one answer is not that
    /// of the Go server. An operation without a case fails it too.
    pub fn check(&self, operation: &str, answer: impl Fn(&Question) -> Answer) {
        let asked: Vec<_> = self.cases(operation).collect();
        let differences: Vec<_> = asked
            .iter()
            .filter_map(|(question, go)| difference(question, go, self.checks_messages, &answer))
            .collect();
        assert!(
            differences.is_empty(),
            "{} of {} cases of {operation} differ:{}",
            differences.len(),
            asked.len(),
            report(&differences)
        );
    }

    /// Returns the questions to `operation` with the answers of the Go server, for a test that has
    /// more to say than [`Vectors::check`]. An operation without a case fails the test.
    pub fn cases(&self, operation: &str) -> impl Iterator<Item = (&Question, &Answer)> {
        let mut cases = self
            .all()
            .filter(move |(question, _)| question.operation() == operation)
            .peekable();
        assert!(
            cases.peek().is_some(),
            "{} has no case of {operation}",
            self.subject
        );
        cases
    }

    /// Returns the questions to every operation with their answers.
    pub fn all(&self) -> impl Iterator<Item = (&Question, &Answer)> {
        self.cases
            .iter()
            .map(|(question, answer)| (question, answer))
    }
}

#[derive(Deserialize)]
struct Stored {
    cases: Vec<Case>,
}

#[derive(Deserialize)]
struct Case {
    op: String,
    #[serde(rename = "in")]
    input: Vec<Value>,
    out: Option<Vec<Value>>,
    /// The code, the message and, when the refusal names one, the field of the request.
    refusal: Option<Vec<String>>,
    panic: Option<String>,
}

/// A string of bytes: a text, or hexadecimal digits when it is no UTF-8.
#[derive(Deserialize)]
#[serde(untagged)]
enum Value {
    Text(String),
    Bytes { hex: String },
}

impl Case {
    fn read(self) -> (Question, Answer) {
        let question = Question::new(&self.op, self.input.iter().map(Value::bytes));
        let answer = match (self.out, self.refusal, self.panic) {
            (Some(out), None, None) => Answer::Results(out.iter().map(Value::bytes).collect()),
            (None, Some(told), None) => {
                let part = |i: usize| told.get(i).cloned().unwrap_or_default();
                Answer::told(part(0), part(1), part(2))
            }
            (None, None, Some(text)) => Answer::Panicked(text),
            _ => panic!("the case of {question:?} has not one answer"),
        };
        (question, answer)
    }
}

impl Value {
    fn bytes(&self) -> Vec<u8> {
        let hex = match self {
            Self::Text(text) => return text.as_bytes().to_vec(),
            Self::Bytes { hex } => hex,
        };
        let digits: Option<Vec<_>> = hex.chars().map(|digit| digit.to_digit(16)).collect();
        let bytes = digits.filter(|digits| digits.len() % 2 == 0).map(|digits| {
            let byte = |pair: &[u32]| u8::try_from(pair[0] * 16 + pair[1]).unwrap_or_default();
            digits.chunks_exact(2).map(byte).collect()
        });
        bytes.unwrap_or_else(|| panic!("{hex:?} is not hexadecimal"))
    }
}
