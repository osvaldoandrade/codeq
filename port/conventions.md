# Conventions of the port

They hold for every change under `crates/`. The decisions behind them are in ADR
[0032](../docs/adr/0032-codeq-is-written-in-rust.md) to
[0035](../docs/adr/0035-crates-and-layers.md).

## Porting

- The Go code of v1.1.0 is the authority: its code, its comments, its tests, and the ADRs with
  their "Since then". Where a comment and the code differ, the code counts, and the difference
  goes into [findings.md](findings.md).
- Keep what somebody outside can see: routes, codes, field names and their order, what is left
  out when it is empty, settings, metrics, logs that tests or `internal/chaos` read, and every
  key and value in the store. Do not translate line by line: design the inside around ownership
  and types.
- A defect of the Go server is kept and written down in `findings.md`. Only one that loses data
  or ends the process is corrected, and written down as well.
- Nothing is left out because it is hard. No `todo!`, no stub, no code in comments. What cannot
  be done in a unit is said in its report.

### What Go does without saying so

| Go | In Rust |
|---|---|
| A handler runs on when its client goes away | The future is dropped at its next `await`. Run a change in a task of its own (ADR 0035) |
| A panic that nobody recovers ends the process | It ends one thread or one task, and the rest runs on without it. Whoever owns a thread has to hear of it (`codeq-engine`, `store.rs`) |
| `defer` gives back what was taken | A guard gives it back in its `Drop`, also when the future is dropped (`codeq-store`, `Taken`) |
| `encoding/json` finds a field in any case, and takes the last of two | `serde` does neither by itself |
| `json.Marshal` writes `<`, `>`, `&`, U+2028 and U+2029 as `\u003c` and so on, and sorts the keys of a map | `codeq_encoding::json` |
| Bytes that are not UTF-8 become U+FFFD in JSON | They are an error for `serde_json` |
| `nil` and an empty list are two values, `null` and `[]` | `Option<Vec<_>>` where both occur |
| `time.Time` writes up to nine digits without trailing zeros, in its own zone | `codeq_encoding::WallTime` |
| The zero time is a value (year 1) | `Option`, and look at what is written for it |
| A whole number wraps around; a division rounds towards zero | Say which one: `wrapping_`, `saturating_`, `checked_` |
| `for` over a map is in random order, over sorted keys on purpose | Look at which of them the code relies on |
| gin answers 404 and not 405, and redirects a path with a slash at its end | So do we |
| `time.Duration` is in nanoseconds and has a sign | `jiff::SignedDuration` where it can be negative |
| Pebble ends the process when its log cannot be written | `OnLoss` of `codeq-engine` |

## Rust

- Rust 1.94, edition 2024, no `unsafe`. `cargo clippy --workspace --all-targets --all-features
  -- -D warnings` is clean. An exception is an `#[expect(…, reason = "…")]` at the smallest
  place.
- One error type for each crate, with `thiserror`. An error says what was being done. No
  `unwrap`, `expect`, `panic!` or index that can fail outside tests, except where the line
  itself shows that it cannot.
- A type of its own for an ID, a sequence, a term, an index, a shard. Names of tasks and
  tenants in an error or a log follow what the Go server does.
- No lock of `std` is held over an `.await`. Each `Mutex` says what it protects, and each type
  with several says in which order they are taken. The order across types is that of the Go
  server: topics, the catalog, the key of a create, the leader gate, tasks in the order of
  their stripes, absolute deadlines, dispatch, leases, what is in flight.
- Every thread and every task has an owner that waits for its end. Every queue has a bound that
  its documentation names.
- A file has about 300 lines, and a reason from 500 on. A function has about 30, and a reason
  from 60 on. No module with the name `utils`, `helpers` or `common`.
- A `pub` item has a comment that says what it promises. Other comments say what the code cannot
  show: why an order matters, what somebody relies on. None tells what changed, and none names a
  Go function.
- `lib.rs` has the documentation of the crate, its modules and what it exports.

## Tests

- A Go test is ported with its cases, or its rule is checked in another way. The name says the
  rule: `a_lease_never_ends_early`.
- Tests do not sleep to wait for something. Time comes from a clock that the test sets, or
  `tokio::time::pause`.
- The default tests of a crate take less than a minute. Random ones print their seed.
- Files for tests go into `tempfile`, and ports are chosen by the system.

## The matrix

`port/matrix/<unit>.csv` belongs to its unit. `python3 port/matrix.py` says how it works.

- `ported` and `covered-by` name the Rust test that fails when the rule is broken. Break the
  rule once to see it.
- `covered-by` and `n/a` say why. "Not needed" is no reason. "Checks that gin calls the
  handler; axum does" is one.
- A row stays `open` until all of this is true.
