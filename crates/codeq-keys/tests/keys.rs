//! Keys are written and read as the Go server writes and reads them.

#![allow(clippy::panic)]

use codeq_keys::{all_queues, all_tasks, done, in_progress, pending, read_pending, result, task};
use codeq_testkit::{Answer, Oracle, Question, Random, answer, vectors};

fn key(question: &Question) -> Answer {
    let text = |i| question.text(i);
    let number = |i| question.number::<u64>(i);
    answer![match question.operation() {
        "key.task" => task(text(0)),
        "key.result" => result(text(0)),
        "key.pending" => pending(text(0), text(1), question.number(2), number(3), text(4)),
        "key.in_progress" => in_progress(text(0), text(1), text(2)),
        "key.done" => done(text(0), text(1), number(2), text(3)),
        other => panic!("{other} is not a key of this crate"),
    }]
}

/// Why not every question is asked here.
const NO_KEY: &str = "a task has names that are UTF-8, and a priority from 0 to 9";

fn is_asked(question: &Question) -> bool {
    question.is_text()
        && (question.operation() != "key.pending"
            || question.text(2).parse().is_ok_and(|p: u8| p < 10))
}

/// Compares how a key is read, if it is that of a ready task. The Go server reads every other key
/// of the queues as well, and names that are no UTF-8, which no task has.
#[track_caller]
fn assert_read(question: &Question, go: &Answer) {
    let Answer::Results(parts) = go else {
        panic!("{question:?}: {go:?}");
    };
    let expected = match parts.as_slice() {
        [command, tenant, state, priority, sequence, id, _]
            if state == b"ready" && [command, tenant, id].into_iter().all(|name| is_utf8(name)) =>
        {
            answer![command, tenant, priority, sequence, id]
        }
        _ => answer![],
    };
    let rust = read_pending(question.bytes(0)).map_or_else(
        || answer![],
        |ready| {
            answer![
                ready.command,
                ready.tenant,
                ready.priority,
                ready.sequence,
                ready.id
            ]
        },
    );
    assert_eq!(rust, expected, "{question:?}");
}

fn is_utf8(name: &[u8]) -> bool {
    std::str::from_utf8(name).is_ok()
}

#[test]
fn a_key_is_written_as_it_always_was() {
    let records = vectors("record-keys").only(NO_KEY, is_asked);
    records.check("key.task", key);
    records.check("key.result", key);
    let queues = vectors("queue-keys").only(NO_KEY, is_asked);
    queues.check("key.pending", key);
    queues.check("key.in_progress", key);
    queues.check("key.done", key);
}

#[test]
fn the_limits_enclose_the_keys_of_a_kind_as_they_always_did() {
    let limits = [all_tasks(), all_queues()];
    let ends = vectors("record-keys");
    for (start, end) in limits {
        let asked = Question::new("key.prefix_end", [&start]);
        let known = ends
            .cases("key.prefix_end")
            .find(|(question, _)| **question == asked);
        assert_eq!(known, Some((&asked, &answer![end])), "{asked:?}");
    }
}

#[test]
fn a_ready_task_is_read_from_its_key_as_it_always_was() {
    for (question, go) in vectors("queue-keys").cases("key.read_queue") {
        assert_read(question, go);
    }
}

/// The parts that a key is made of, and what looks like one.
const PARTS: &[&[u8]] = &[
    b"codeq/q/",
    b"render",
    b"acme",
    b"_",
    b"/",
    b"/",
    b"pending",
    b"/pending/",
    b"/delayed/",
    b"/inprog/",
    b"/dlq/",
    b"/done/",
    b"\x05/",
    b"\x00",
    b"\x0a",
    b"t1",
];

fn some_key(random: &mut Random) -> Vec<u8> {
    if random.one_in(2) {
        let mut key = b"codeq/q/".to_vec();
        for _ in 0..random.below(10) {
            key.extend(random.pick(PARTS));
        }
        return key;
    }
    let sequence = if random.one_in(2) {
        random.size()
    } else {
        0x2f2f_2f2f_2f2f_2f2f
    };
    let names = ["render", "pending", "", "a/b", "_", "done"];
    let (command, tenant, id) = (
        random.pick(&names),
        random.pick(&names),
        random.pick(&names),
    );
    let priority = random.below(12) as u8;
    let key = pending(command, tenant, priority, sequence, id);
    if random.one_in(4) {
        random.with_mistake(&key)
    } else {
        key
    }
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-keys -- --ignored"]
fn any_ready_task_is_read_from_its_key_as_it_always_was() {
    let mut random = Random::fresh();
    let questions: Vec<_> = (0..300_000)
        .map(|_| Question::new("key.read_queue", [some_key(&mut random)]))
        .collect();
    let answers = Oracle::start().ask_all(&questions);
    for (question, go) in questions.iter().zip(&answers) {
        assert_read(question, go);
    }
}

/// Reports whether the character is one of the capital letters that Unicode has since its versions
/// 16 and 17. The tables of the Go server are those of version 15, which does not know them. No
/// name that a request can bring has one.
const fn is_new(c: char) -> bool {
    matches!(c, 'Ᲊ' | 'Ɤ' | 'Ꟍ' | '\u{a7ce}' | '\u{a7d2}' | '\u{a7d4}' | 'Ꟛ' | 'Ƛ'
        | '\u{10d50}'..='\u{10d65}' | '\u{16ea0}'..='\u{16eb8}')
}

#[test]
#[ignore = "needs Go: cargo test -p codeq-keys -- --ignored"]
fn any_character_of_a_name_is_lowered_as_it_always_was() {
    let mut characters = ('\0'..=char::MAX).filter(|c| !is_new(*c));
    Oracle::start().compare(characters.clone().count(), key, |_| {
        let name = characters.next().unwrap_or('a').to_string();
        Question::new("key.in_progress", [&name, "", "t1"])
    });
}
