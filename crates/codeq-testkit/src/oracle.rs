//! The Go server as a process that answers questions.

use std::io::{self, BufReader, BufWriter, Read, Write};
use std::path::{Path, PathBuf};
use std::process::{Child, ChildStdin, ChildStdout, Command, Stdio};
use std::sync::OnceLock;
use std::time::{Duration, Instant};

use crate::compare::{Difference, SHOWN, difference, exception, report};
use crate::random::{SEED, setting};
use crate::{Answer, Question, Random};

/// The oracle to take, instead of building one.
const BINARY: &str = "CODEQ_ORACLE_BIN";
/// How many cases a comparison has, instead of what the test says.
const CASES: &str = "CODEQ_CASES";

/// How many questions are asked before the answers are compared.
const BATCH: usize = 20_000;

/// A running `port/oracle`, which answers questions with the code of the Go server.
///
/// It comes from the file that `CODEQ_ORACLE_BIN` names. Without that variable, `go build` makes it
/// once for the process, which takes a minute the first time and a second when nothing changed. A
/// test that starts one needs Go, so it is `#[ignore]` with a reason that says so.
#[derive(Debug)]
pub struct Oracle {
    process: Child,
    questions: Option<BufWriter<ChildStdin>>,
    answers: BufReader<ChildStdout>,
    checks_messages: bool,
}

impl Oracle {
    /// Starts the process, and fails the test when it cannot.
    pub fn start() -> Self {
        static BUILT: OnceLock<PathBuf> = OnceLock::new();
        let path = BUILT.get_or_init(|| std::env::var_os(BINARY).map_or_else(build, PathBuf::from));
        let started = Command::new(path)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn();
        let mut process =
            started.unwrap_or_else(|error| panic!("start {}: {error}", path.display()));
        let (Some(input), Some(output)) = (process.stdin.take(), process.stdout.take()) else {
            panic!("the oracle has no pipes");
        };
        Self {
            process,
            questions: Some(BufWriter::with_capacity(1 << 18, input)),
            answers: BufReader::with_capacity(1 << 18, output),
            checks_messages: true,
        }
    }

    /// Compares the codes of refusals only, and not their texts and the fields they name. `why`
    /// says who else compares them, or why the two servers may differ.
    #[must_use]
    pub fn codes_only(mut self, why: &str) -> Self {
        exception("the oracle: only the codes are compared", why);
        self.checks_messages = false;
        self
    }

    /// Returns the answer of the Go server to one question. [`Oracle::ask_all`] is much faster for
    /// many.
    pub fn ask(&mut self, question: &Question) -> Answer {
        self.ask_all(std::slice::from_ref(question)).remove(0)
    }

    /// Returns the answers to all questions, in their order. A question that makes no sense, to an
    /// unknown operation or with a field of a wrong kind, fails the test.
    pub fn ask_all(&mut self, questions: &[Question]) -> Vec<Answer> {
        let replies = self.replies(questions);
        let answers = replies.into_iter().zip(questions);
        answers
            .map(|(reply, question)| match reply {
                Ok(answer) => answer,
                Err(why) => panic!("{question:?} makes no sense: {why}"),
            })
            .collect()
    }

    /// Draws `cases` questions, and fails the test when `answer` says something else than the Go
    /// server about one of them.
    ///
    /// The failure shows the differences with inputs that are as short as possible, and the seed.
    /// The same test with that seed in `CODEQ_SEED` finds the same differences. `CODEQ_CASES`
    /// replaces the number of cases, for a longer run. A comparison of no case at all fails.
    pub fn compare(
        &mut self,
        cases: usize,
        answer: impl Fn(&Question) -> Answer,
        mut draw: impl FnMut(&mut Random) -> Question,
    ) {
        let cases = setting(CASES).map_or(cases, |n| usize::try_from(n).unwrap_or(usize::MAX));
        assert!(cases > 0, "no case is compared; {CASES} sets how many");
        let mut random = Random::fresh();
        let mut asked = 0;
        while asked < cases {
            let batch: Vec<_> = std::iter::repeat_with(|| draw(&mut random))
                .take(BATCH.min(cases - asked))
                .collect();
            asked += batch.len();
            let answers = self.ask_all(&batch);
            let pairs = batch.iter().zip(&answers);
            let differences: Vec<_> = pairs
                .filter_map(|(question, go)| {
                    difference(question, go, self.checks_messages, &answer)
                })
                .collect();
            if !differences.is_empty() {
                let found = differences.len();
                let shortest = self.shortened(differences, &answer);
                panic!(
                    "{found} of the first {asked} cases differ. The line with {SEED} above repeats them.{}",
                    report(&shortest)
                );
            }
        }
    }

    /// Returns some of the differences, each with the shortest input that was found for it.
    fn shortened(
        &mut self,
        differences: Vec<Difference>,
        answer: &impl Fn(&Question) -> Answer,
    ) -> Vec<Difference> {
        let end = Instant::now() + Duration::from_secs(20);
        let mut shortest: Vec<Difference> = Vec::new();
        for mut each in differences {
            if shortest.len() == SHOWN || Instant::now() > end {
                break;
            }
            while let Some(shorter) = self.shorter(&each, answer) {
                each = shorter;
            }
            if shortest.iter().all(|known| known.question != each.question) {
                shortest.push(each);
            }
        }
        shortest
    }

    /// Returns a difference whose question has a part less than that of `known`, if there is one.
    fn shorter(
        &mut self,
        known: &Difference,
        answer: &impl Fn(&Question) -> Answer,
    ) -> Option<Difference> {
        for i in 0..known.question.len() {
            let field = known.question.bytes(i);
            let mut part = field.len();
            while part > 0 {
                let questions: Vec<_> = without_part(field, part)
                    .map(|rest| known.question.with(i, rest))
                    .collect();
                let replies = self.replies(&questions);
                let found = questions.iter().zip(&replies).find_map(|(question, go)| {
                    difference(question, go.as_ref().ok()?, self.checks_messages, answer)
                });
                if found.is_some() {
                    return found;
                }
                part /= 2;
            }
        }
        None
    }

    /// Returns what the oracle says to each question: an answer, or why it makes no sense.
    fn replies(&mut self, questions: &[Question]) -> Vec<Result<Answer, String>> {
        let (Some(to), from) = (&mut self.questions, &mut self.answers) else {
            panic!("the oracle has ended");
        };
        // The pipes hold little. Whoever writes all questions before reading an answer waits for
        // ever.
        let replies = std::thread::scope(|scope| {
            let sent = scope.spawn(|| {
                questions.iter().try_for_each(|each| send(to, each))?;
                to.flush()
            });
            let read: io::Result<Vec<_>> = questions.iter().map(|_| receive(from)).collect();
            sent.join().unwrap_or(Ok(())).and(read)
        });
        replies.unwrap_or_else(|error| panic!("the oracle has stopped: {error}"))
    }
}

impl Drop for Oracle {
    fn drop(&mut self) {
        // It ends with its input.
        self.questions = None;
        if self.process.wait().is_err() {
            drop(self.process.kill());
        }
    }
}

/// Returns `field` without each of its parts of `part` bytes. A text stays UTF-8.
fn without_part(field: &[u8], part: usize) -> impl Iterator<Item = Vec<u8>> + '_ {
    let is_text = std::str::from_utf8(field).is_ok();
    (0..field.len()).step_by(part).filter_map(move |start| {
        let end = field.len().min(start + part);
        let rest = [&field[..start], &field[end..]].concat();
        (!is_text || std::str::from_utf8(&rest).is_ok()).then_some(rest)
    })
}

/// Builds the oracle with the version of Go that builds the server.
fn build() -> PathBuf {
    let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("../..");
    let version = std::fs::read_to_string(root.join(".go-version"))
        .unwrap_or_else(|error| panic!("read .go-version: {error}"));
    let path = root.join("bin/oracle");
    let built = Command::new("go")
        .args(["build", "-o"])
        .arg(&path)
        .arg("./port/oracle")
        .env("GOTOOLCHAIN", format!("go{}", version.trim()))
        .current_dir(&root)
        .status();
    match built {
        Ok(status) if status.success() => path,
        Ok(status) => panic!("go build ./port/oracle: {status}"),
        Err(error) => {
            panic!("this test needs Go, or an oracle in {BINARY} (go build ./port/oracle): {error}")
        }
    }
}

fn send(to: &mut impl Write, question: &Question) -> io::Result<()> {
    let operation = question.operation().as_bytes();
    let fields = || std::iter::once(operation).chain(question.fields().iter().map(Vec::as_slice));
    let length = 4 + fields().map(|field| 4 + field.len()).sum::<usize>();
    send_length(to, length)?;
    send_length(to, fields().count())?;
    for field in fields() {
        send_length(to, field.len())?;
        to.write_all(field)?;
    }
    Ok(())
}

fn send_length(to: &mut impl Write, length: usize) -> io::Result<()> {
    let length = u32::try_from(length).map_err(io::Error::other)?;
    to.write_all(&length.to_be_bytes())
}

fn receive(from: &mut impl Read) -> io::Result<Result<Answer, String>> {
    receive_length(from)?;
    let mut kind = [0];
    from.read_exact(&mut kind)?;
    let count = receive_length(from)?;
    let mut fields = Vec::with_capacity(count);
    for _ in 0..count {
        let mut field = vec![0; receive_length(from)?];
        from.read_exact(&mut field)?;
        fields.push(field);
    }
    let text = |i: usize| {
        let field = fields.get(i).map_or(&[][..], Vec::as_slice);
        String::from_utf8_lossy(field).into_owned()
    };
    match kind[0] {
        0 => Ok(Ok(Answer::Results(fields))),
        1 => Ok(Ok(Answer::told(text(0), text(1), text(2)))),
        2 => Ok(Ok(Answer::Panicked(text(0)))),
        3 => Ok(Err(text(0))),
        other => Err(io::Error::other(format!("an answer of the kind {other}"))),
    }
}

fn receive_length(from: &mut impl Read) -> io::Result<usize> {
    let mut length = [0; 4];
    from.read_exact(&mut length)?;
    usize::try_from(u32::from_be_bytes(length)).map_err(io::Error::other)
}
