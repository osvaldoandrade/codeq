# Guide for the one who ports a unit

A unit of [units.toml](units.toml) is one branch `port/<unit>` and one pull request into `rust`.
Read [conventions.md](conventions.md) first.

## Before writing

1. `python3 port/matrix.py --list <unit>` shows what the unit owes.
2. Read **all** Go files of the unit, their tests, and the ADRs that they name, with the "Since
   then" at their end. Write down each rule that the types do not show. They are what gets lost.
3. Read `port/gap/<unit>.md`, if there is one. It has the rules of the unit that no test from the
   outside sees, in words. Each of them gets a test in Rust. It is no replacement for step 2: it
   was written by reading too, and can lack a rule.
4. Look at the public interface of the crates that the unit uses, and at who will use the unit.

## While writing

- Write only in the crates of the unit and in its own file of the matrix. What another crate, the
  root `Cargo.toml` or `units.toml` needs is asked of the one who integrates. Only the points under
  `also` of your own unit are yours to delete, each in the commit that does it.
- Use a target directory of your own, and three jobs: others build at the same time.

  ```sh
  export CARGO_TARGET_DIR=$PWD/target/unit CARGO_BUILD_JOBS=3
  ```

- Never change a Go file to make a comparison pass.
- Write the test behind the rule that it protects, at the end of the line in `port/gap/<unit>.md`:
  `` Rust: `crates/<crate>/src/<file>/tests.rs::<test>` ``. It has to fail when the rule is broken.
  Where there is nothing to test, the line ends with `Rust: none -- ` and the reason. A rule that is
  wrong is corrected there, and the pull request says so. The last line has the number of the rules:
  whoever adds or removes one changes it, and says why.

## Go

What the port adds in Go lies in `conformance/`: tests that talk to a server from the outside, and
so can judge both. `conformance/node` runs the server, `CODEQ_SERVER_BIN` says which one. Lint with
the Go version of the repository:

```sh
make tools-lint
GOTOOLCHAIN=go$(cat .go-version) bin/tools/golangci-lint run --timeout=5m ./conformance/...
```

## Before the pull request

```sh
cargo fmt --all --check
cargo clippy -p <crate> --all-targets --all-features --locked -- -D warnings
cargo test -p <crate> --all-features --locked
RUSTDOCFLAGS='-D warnings' cargo doc -p <crate> --no-deps --locked
cargo test -p codeq-testkit --test layers --locked
cargo deny check
python3 port/matrix.py --complete <unit>
python3 port/matrix.py --compiled
python3 port/gap/gap.py --compiled
python3 port/matrix.py --shared
```

Report what these commands have printed. A check that was not run is reported as not run.

The pull request says:

1. What the crate offers to others.
2. The rules that only a comment, an ADR or a test of Go told, and the Rust test for each. Those
   of `port/gap/<unit>.md` have theirs there: `gap.py --check` lets no unit with `done = true` have
   a rule without one.
3. What differs from Go, and why. What was found wrong in Go, as it is in `findings.md`.
4. What is missing. An empty list means that you have looked.

## Review

Somebody who has not written the unit reads the Go code first, then the Rust code, and the
report last. They look for the rule that is missing, take samples of the matrix and of the rules
in `port/gap` and break the code to see the named test fail. They answer GO or NO-GO with the reasons.
