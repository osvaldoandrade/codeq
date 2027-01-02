#!/usr/bin/env python3
"""Tries to get past the check of the rules: python3 port/gap/gap_test.py"""

import contextlib
import io
import pathlib
import tempfile
import unittest

import gap

UNITS = """
[[unit]]
name = "store"
files = ["internal/store/"]
"""
GO = "package store\n\nfunc Claim() {\n}\n\nfunc (s *Store[K]) Close() {}\n"
GO_TEST = """package store

func TestClaim(t *testing.T) {}

func claimAll(t *testing.T) {}

func Testify() {}

func TestMain(m *testing.M) {}

func (s *suite) TestClaim() {}

func FuzzClaim(f *testing.F) {}

func BenchmarkClaim(b *testing.B) {}

func Example() {}
"""
PLACE, TEST, UNTESTED = "`internal/store/claim.go::Claim`", "`internal/store/claim_test.go::TestClaim`", "no test"
RULE = f"- [race] A claim looks twice. {PLACE}, {TEST}"
RUST = "`crates/store/src/claim/tests.rs::claims`"


class Lists(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        before = gap.ROOT, gap.HERE, gap.WORK, gap.matrix.ROOT, gap.matrix.PORT
        self.addCleanup(lambda: self.move(*before))
        root = pathlib.Path(directory.name).resolve()
        self.move(root, root / "port/gap", root / "target/gap", root, root / "port")
        self.write("port/units.toml", UNITS)
        self.write("internal/store/claim.go", GO)
        self.write("internal/store/claim_test.go", GO_TEST)
        self.write("crates/store/src/claim/tests.rs", "#[test]\nfn claims() {}\n\n#[test]\n#[ignore]\nfn later() {}\n")

    def move(self, *places):
        gap.ROOT, gap.HERE, gap.WORK, gap.matrix.ROOT, gap.matrix.PORT = places

    def write(self, name, text):
        path = gap.ROOT / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def found(self, *lines, targets=None, name="store", end=None):
        """Checks a list of these lines. Its end says how many rules it has, if not told otherwise."""
        end = f"Rules: {sum(line.startswith('- ') for line in lines)}." if end is None else end
        self.write(f"port/gap/{name}.md", "\n".join(["# store\n\nThe file `claim.go` has the most.\n\n## The rest\n", *lines, "", end, ""]))
        return gap.check(targets)

    def done(self):
        self.write("port/units.toml", UNITS + "done = true\n")

    def test_a_list_in_order(self):
        self.assertEqual(self.found(RULE, f"- A store closes once. `internal/store/claim.go::Store.Close`, {UNTESTED}"), [])

    def test_what_a_rule_has_to_name(self):
        for line, problem in {
            f"- Nobody knows where. {TEST}": "says not where",
            f"- Nobody tests it. {PLACE}": "names no test",
            f"- {PLACE}, `internal/store/claim_test.go::TestClose`": "has no test TestClose",
            f"- `internal/store/claim.go::Close`, {TEST}": "has no function Close",
            f"- `internal/store/close.go::Close`, {TEST}": "close.go does not exist",
        }.items():
            with self.subTest(line):
                found = self.found(line)
                self.assertEqual(len(found), 1, found)
                self.assertIn(problem, found[0])

    def test_a_helper_is_no_test(self):
        for name in ("claimAll", "Testify", "TestMain", "suite.TestClaim"):
            with self.subTest(name):
                helper = f"`internal/store/claim_test.go::{name}`"
                self.assertEqual(self.found(f"- Nobody tests it. {PLACE}, {helper}"), [f"store.md:7: {name} in internal/store/claim_test.go is no test"])
                self.assertEqual(len(self.found(f"{RULE}, {helper}")), 1)
        for name in ("FuzzClaim", "BenchmarkClaim", "Example"):
            with self.subTest(name):
                self.assertEqual(self.found(f"- Somebody tests it. {PLACE}, `internal/store/claim_test.go::{name}`"), [])

    def test_a_rule_that_has_gone(self):
        prose = "A claim looks twice, as `claim.go` says."
        for lines, end, problem in (
            ([RULE], "Rules: 2.", "has 1 rules, and its last line says 2"),
            ([RULE, prose], "Rules: 2.", "has 1 rules, and its last line says 2"),
            ([RULE, RULE, RULE], "Rules: 2.", "has 3 rules, and its last line says 2"),
            ([], "Rules: 1.", "has 0 rules, and its last line says 1"),
            ([RULE], "", "has 1 rules, and its last line does not say so"),
            ([RULE], "Rules: 1.\n\nMore words.", "has 1 rules, and its last line does not say so"),
        ):
            with self.subTest(lines=len(lines), end=end):
                self.assertEqual(self.found(*lines, end=end), [f"store.md: {problem}"])

    def test_a_place_in_another_form(self):
        for place in (
            "`internal/store/claim.go:Claim`", "`internal/store/claim.go:3`", "internal/store/claim.go::Claim", "`internal/store/claim.go`",
            "internal/store/gone.go", "`internal/store/gone.go::Claim()`", "`crates/store/src/claim/tests.rs`",
        ):
            with self.subTest(place):
                found = self.found(f"{RULE}, {place}")
                self.assertEqual(len(found), 1, found)
                self.assertIn("another form", found[0])

    def test_a_rule_in_another_form(self):
        text = RULE.removeprefix("- ")
        for line in (f"* {text}", f"+ {text}", f"  {RULE}", f"\t{RULE}", f"-{text}", f"1. {text}", f"  * {text}", text, "* A rule without a place."):
            with self.subTest(line):
                found = self.found(line)
                self.assertEqual(len(found), 1, found)
                self.assertIn("one line that begins with", found[0])

    def test_a_list_of_no_unit(self):
        self.assertEqual(self.found(RULE, name="storage"), ["storage.md belongs to no unit"])

    def test_the_tests_in_rust(self):
        for rust, problem in {
            f" Rust: {RUST}": None,
            f" Rust: {RUST}, `crates/store/src/claim/tests.rs::later`": None,
            " Rust: none -- the engine has no such call": None,
            " Rust: none": "why there is nothing",
            " Rust: later": "names no test after",
            " Rust: `crates/store/src/claim/tests.rs::close`": "has no test 'close'",
            " Rust: `crates/store/src/close.rs::claims`": "does not exist",
            " Rust: `port/claim.rs::claims`": "no file in Rust under crates/",
        }.items():
            with self.subTest(rust):
                found = self.found(RULE + rust)
                self.assertEqual(len(found), 1 if problem else 0, found)
                self.assertTrue(problem is None or problem in found[0], found)

    def test_a_unit_that_is_done_has_a_test_for_every_rule(self):
        self.assertEqual(self.found(RULE), [])
        self.done()
        self.assertEqual(len(self.found(RULE, f"{RULE} Rust: {RUST}")), 1)
        self.assertEqual(self.found(f"{RULE} Rust: {RUST}"), [])

    def test_a_test_that_cargo_does_not_run(self):
        targets = [(pathlib.Path("crates/store/src/lib.rs"), {"claim::tests::claims"}, {"claim::tests::later"})]
        self.assertEqual(self.found(f"{RULE} Rust: {RUST}", targets=targets), [])
        self.assertIn("does not run later", self.found(f"{RULE} Rust: `crates/store/src/claim/tests.rs::later`", targets=targets)[0])

    def test_code_that_no_profile_knows_is_not_reached(self):
        self.found(RULE, f"- A store closes once. `internal/store/claim.go::Store.Close`, {UNTESTED}")
        self.write("target/gap/outside.out", f"mode: set\n{gap.MODULE}internal/store/claim.go:3.14,4.2 1 1\n")
        with contextlib.redirect_stdout(io.StringIO()) as out:
            gap.reached_rules()
        self.assertEqual([line.split()[0] for line in out.getvalue().splitlines()[:2]], ["reached", "unknown"])


if __name__ == "__main__":
    unittest.main()
