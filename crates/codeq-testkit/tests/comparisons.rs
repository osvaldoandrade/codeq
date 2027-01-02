//! A comparison fails when the answers differ, and says where.

#![allow(clippy::unwrap_used, clippy::panic)]

use std::panic::{AssertUnwindSafe, catch_unwind};

use codeq_testkit::{Answer, Oracle, Question, Random, answer, vectors};

/// Returns what a test says that fails.
fn failure(test: impl FnOnce()) -> String {
    let panic = catch_unwind(AssertUnwindSafe(test)).unwrap_err();
    *panic.downcast::<String>().unwrap()
}

/// The FNV-1a hash that chooses the shard of a key.
fn shard(question: &Question) -> Answer {
    let start = 0xcbf2_9ce4_8422_2325_u64;
    let hash = question.bytes(0).iter().fold(start, |hash, byte| {
        (hash ^ u64::from(*byte)).wrapping_mul(0x0100_0000_01b3)
    });
    answer![hash % question.number::<u64>(1)]
}

#[test]
fn a_right_answer_passes() {
    vectors("hashes").check("hash.shard", shard);
}

#[test]
fn a_wrong_answer_fails_with_its_question() {
    let wrong = |_: &Question| answer!["no"];
    let text = failure(|| vectors("hashes").check("hash.shard", wrong));
    assert!(text.contains("hash.shard(\"t1\""), "{text}");
    assert!(text.contains("Rust: \"no\""), "{text}");
}

#[test]
fn a_panic_is_a_wrong_answer() {
    let text = failure(|| vectors("hashes").check("hash.shard", |_| panic!("no shards")));
    assert!(text.contains("a panic: no shards"), "{text}");
}

#[test]
fn an_operation_without_a_case_fails() {
    let text = failure(|| vectors("hashes").check("hash.nothing", shard));
    assert!(text.contains("no case of hash.nothing"), "{text}");
}

#[test]
fn a_subject_that_is_not_there_fails() {
    assert!(failure(|| drop(vectors("nothing"))).contains("nothing.json"));
}

#[test]
fn the_text_of_a_refusal_counts_unless_a_test_says_why_not() {
    let refusals =
        || vectors("canonical-json").only("one is enough", |question| question.bytes(0) == b"{");
    let refuse = |_: &Question| Answer::refused("invalid_request");
    let text = failure(|| refusals().check("json.payload", refuse));
    assert!(text.contains("json.payload(\"{\")"), "{text}");
    refusals()
        .codes_only("the handler has the text")
        .check("json.payload", refuse);
    let text = failure(|| drop(refusals().codes_only(" ")));
    assert!(text.contains("nothing says why"), "{text}");
}

#[test]
fn a_comparison_of_an_operation_that_is_not_there_fails() {
    let text = failure(|| vectors("hashes").cases("hash.nothing").for_each(drop));
    assert!(text.contains("no case of hash.nothing"), "{text}");
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-testkit -- --ignored"]
fn a_comparison_of_no_case_fails() {
    let draw = |_: &mut Random| Question::new("hash.shard", ["t1", "8"]);
    let text = failure(|| Oracle::start().compare(0, shard, draw));
    assert!(text.contains("no case is compared"), "{text}");
}

#[test]
fn a_seed_gives_the_same_inputs_again() {
    let draw = |seed| {
        let mut random = Random::seeded(seed);
        (
            random.json(3),
            random.time(),
            random.bytes(9),
            random.between(-3, 3),
        )
    };
    assert_eq!(draw(1), draw(1));
    assert_ne!(draw(1), draw(2));
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-testkit -- --ignored"]
fn the_oracle_answers_what_the_vectors_say() {
    let mut oracle = Oracle::start();
    for subject in [
        "canonical-json",
        "hashes",
        "queue-keys",
        "record-keys",
        "times",
    ] {
        let known = vectors(subject);
        let (questions, expected): (Vec<_>, Vec<_>) = known
            .all()
            .map(|(question, go)| (question.clone(), go))
            .unzip();
        for (answer, expected) in oracle.ask_all(&questions).iter().zip(expected) {
            assert_eq!(answer, expected);
        }
    }
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-testkit -- --ignored"]
fn a_difference_is_shown_with_a_short_input() {
    let wrong = |question: &Question| match question.bytes(0).contains(&b'x') {
        true => answer!["no"],
        false => shard(question),
    };
    let draw =
        |random: &mut Random| Question::new("hash.shard", [random.bytes(300), b"8".to_vec()]);
    let text = failure(|| Oracle::start().compare(10_000, wrong, draw));
    assert!(text.contains("hash.shard(\"x\", \"8\")"), "{text}");
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-testkit -- --ignored"]
fn a_question_without_sense_fails() {
    let unknown = Question::new("no.operation", [""]);
    let text = failure(|| drop(Oracle::start().ask(&unknown)));
    assert!(text.contains("makes no sense"), "{text}");
}
