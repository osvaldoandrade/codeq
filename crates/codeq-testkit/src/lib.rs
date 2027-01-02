//! What the tests of several crates share: vectors, fakes, clocks and faults.
//!
//! # Comparing with the Go server
//!
//! Whatever codeQ encodes, decodes, hashes, rounds or computes comes out of the Rust code bit for
//! bit as out of the Go code. Two things say what the Go code gives, and a unit uses both with the
//! same closure, which answers a [`Question`] with the Rust code:
//!
//! - [`vectors`] reads the answers of the Go code to questions that somebody chose. They are in
//!   `port/vectors`, so this test needs no Go and always runs.
//! - [`Oracle`] asks the Go code about inputs that a random test makes up. It needs Go, so the test
//!   is `#[ignore]` with a reason that says how to run it: what was not compared must not look as if
//!   it had passed.
//!
//! ```no_run
//! use codeq_testkit::{Answer, Oracle, Question, answer, vectors};
//!
//! fn shard(question: &Question) -> Answer {
//!     let (key, shards) = (question.bytes(0), question.number::<u64>(1));
//! #   fn shard_of(_: &[u8], _: u64) -> u64 { 0 }
//!     answer![shard_of(key, shards)]
//! }
//!
//! # /*
//! #[test]
//! # */
//! fn a_key_has_the_shard_it_always_had() {
//!     vectors("hashes").check("hash.shard", shard);
//! }
//!
//! # /*
//! #[test]
//! #[ignore = "needs Go: cargo test -- --ignored"]
//! # */
//! fn any_key_has_the_shard_it_always_had() {
//!     Oracle::start().compare(100_000, shard, |random| {
//!         let (length, shards) = (random.below(40), 1 + random.below(64));
//!         Question::new("hash.shard", [random.bytes(length), shards.to_string().into()])
//!     });
//! }
//! ```
//!
//! `go run ./port/oracle -list` prints every operation with its fields and the functions of the Go
//! server behind it. An operation that is missing belongs into `port/oracle/ops`.

#![expect(clippy::panic, reason = "a comparison that fails ends its test")]

mod compare;
mod oracle;
mod question;
mod random;
mod vectors;

pub use oracle::Oracle;
pub use question::{Answer, Field, Question};
pub use random::Random;
pub use vectors::{Vectors, vectors};
