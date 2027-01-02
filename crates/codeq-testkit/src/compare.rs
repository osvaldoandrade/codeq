//! Comparing the answers of the two servers, and saying where they differ.

use std::any::Any;
use std::panic::{AssertUnwindSafe, catch_unwind};

use crate::{Answer, Question};

/// How many differences a failure shows.
pub(crate) const SHOWN: usize = 12;

/// Prints what a test does not compare, and why. A reason that is empty fails the test.
#[expect(clippy::print_stderr, reason = "a test shows its output when it fails")]
pub(crate) fn exception(what: &str, why: &str) {
    assert!(!why.trim().is_empty(), "{what}, and nothing says why");
    eprintln!("{what}: {why}");
}

/// A question that the two answer in different ways.
pub(crate) struct Difference {
    pub(crate) question: Question,
    pub(crate) go: Answer,
    /// The answer, or the text of a panic.
    pub(crate) rust: Result<Answer, String>,
}

/// Returns the difference between `go` and what `answer` says, if there is one. A panic of the
/// Rust code is one always.
pub(crate) fn difference(
    question: &Question,
    go: &Answer,
    checks_messages: bool,
    answer: impl Fn(&Question) -> Answer,
) -> Option<Difference> {
    let rust = catch_unwind(AssertUnwindSafe(|| answer(question))).map_err(|text| said(&*text));
    if rust
        .as_ref()
        .is_ok_and(|rust| go.agrees(rust, checks_messages) && !matches!(go, Answer::Panicked(_)))
    {
        return None;
    }
    if let (Answer::Panicked(_), Ok(Answer::Panicked(_))) = (go, &rust) {
        return None;
    }
    Some(Difference {
        question: question.clone(),
        go: go.clone(),
        rust,
    })
}

/// Returns the text of a panic.
fn said(panic: &(dyn Any + Send)) -> String {
    let text = panic.downcast_ref::<String>().map(String::as_str);
    text.or_else(|| panic.downcast_ref::<&str>().copied())
        .unwrap_or("?")
        .to_owned()
}

/// Returns a text with the first differences.
pub(crate) fn report(differences: &[Difference]) -> String {
    let mut text: String = differences.iter().take(SHOWN).map(shown).collect();
    if differences.len() > SHOWN {
        text.push_str(&format!("\nand {} more", differences.len() - SHOWN));
    }
    text
}

fn shown(difference: &Difference) -> String {
    let Difference { question, go, rust } = difference;
    let rust = match rust {
        Ok(answer) => format!("{answer:?}"),
        Err(panic) => format!("a panic: {panic}"),
    };
    format!("\n{question:?}\n    Go:   {go:?}\n    Rust: {rust}")
}
