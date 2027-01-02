#!/usr/bin/env python3
"""Tries to get past the check of the matrix: python3 port/matrix_test.py"""

import contextlib
import io
import pathlib
import subprocess
import tempfile
import unittest

import matrix

UNITS = """
[[unit]]
name = "store"
files = ["internal/store/"]

[[unit]]
name = "raft"
upstream = "example.org/raft@v1"
digest = "{digest}"
files = []
"""
RAFT = ["example.org/raft@v1/log.go", "example.org/raft@v1/log_test.go::TestLog"]
GO, GO_TEST = "internal/store/claim.go", "internal/store/claim_test.go::TestClaim"
RUST = "crates/store/src/claim/tests.rs"
CLAIMS = "package conformance\n\nfunc TestClaims(t *testing.T) {}\n"


class Repository(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        directory = tempfile.TemporaryDirectory()
        cls.addClassCleanup(directory.cleanup)
        cls.root = pathlib.Path(directory.name).resolve()
        subprocess.run(["git", "init", "-q", "--template="], cwd=cls.root, check=True)

    def setUp(self):
        before = matrix.ROOT, matrix.PORT, matrix.MATRIX
        self.addCleanup(lambda: self.move(*before))
        self.move(self.root, self.root / "port", self.root / "port/matrix")
        self.write("port/units.toml", UNITS.format(digest=matrix.digest(RAFT)))
        self.write(GO, "package store\n")
        self.write(GO_TEST.partition("::")[0], "package store\n\nfunc TestClaim(t *testing.T) {}\n")
        self.write("conformance/claim_test.go", CLAIMS)
        self.write(".github/workflows/ci.yml", "      - run: |\n          go test -race \\\n            ./...\n")
        self.write("Makefile", "")
        self.write(RUST, "#[test]\nfn claims() {}\n\n#[test]\n#[ignore]\nfn later() {}\n")
        self.rows("raft", *([row, "open", ""] for row in RAFT))
        self.rows("store", [GO, "open", ""], [GO_TEST, "open", ""])
        self.git_add()

    def move(self, *places):
        matrix.ROOT, matrix.PORT, matrix.MATRIX = places

    def git_add(self):
        subprocess.run(["git", "add", "-A"], cwd=self.root, check=True)

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def rows(self, unit, *rows):
        lines = [",".join(matrix.HEADER), *(",".join(row) for row in rows)]
        self.write(f"port/matrix/{unit}.csv", "\n".join(lines) + "\n")

    def with_evidence(self, disposition, evidence, targets=None):
        row = [GO_TEST, disposition, evidence]
        return list(matrix.problems("store", [row], matrix.Evidence(targets)))

    def update(self):
        with contextlib.redirect_stdout(io.StringIO()):
            return matrix.update()

    def test_an_open_matrix_is_in_order_and_not_complete(self):
        self.assertEqual(matrix.check(), [])
        self.assertEqual(len(matrix.check(complete="store")), 2)
        self.assertEqual(len(matrix.check(complete="")), 4)

    def test_a_unit_that_is_done_has_no_open_row(self):
        units = (self.root / "port/units.toml").read_text()
        done = units.replace('name = "store"', 'name = "store"\ndone = true')
        self.write("port/units.toml", done)
        self.assertEqual(len(matrix.check()), 2)
        self.rows("store", *([row, "n/a", "nothing has used it"] for row in (GO, GO_TEST)))
        self.assertEqual(matrix.check(), [])
        self.write("port/units.toml", done.replace("done = true", 'done = true\nalso = ["a start"]'))
        self.assertEqual(len(matrix.check()), 1)

    def test_a_test_that_many_rows_name_is_listed(self):
        rows = [[f"{GO_TEST}{n}", "ported", f"{RUST}::claims"] for n in range(6)]
        self.rows("store", *rows[:5])
        self.assertEqual(matrix.shared(), [])
        self.rows("store", *rows)
        self.assertEqual(len(matrix.shared()), 1)

    def test_evidence_that_proves_something(self):
        for disposition, evidence in [
            ("blackbox", "conformance/claim_test.go::TestClaims"),
            ("ported", f"{RUST}::claims"),
            ("covered-by", f"{RUST}::claims -- it claims the same task twice"),
            ("n/a", "the type does not exist in Rust"),
        ]:
            self.assertEqual(self.with_evidence(disposition, evidence), [], disposition)

    def test_evidence_that_proves_nothing(self):
        for disposition, evidence in [
            ("ported", f"{RUST}::"),
            ("ported", RUST),
            ("ported", f"{RUST}::claim"),
            ("ported", "crates/store/src/gone.rs::claims"),
            ("ported", "conformance/claim_test.go::TestClaims"),
            ("ported", ""),
            ("blackbox", GO_TEST),
            ("blackbox", "conformance/claim_test.go::"),
            ("blackbox", f"{RUST}::claims"),
            ("covered-by", f"{RUST}::claims"),
            ("covered-by", f"{RUST}::claims -- "),
            ("n/a", "          "),
            ("open", f"{RUST}::claims"),
            ("done", f"{RUST}::claims"),
        ]:
            self.assertEqual(len(self.with_evidence(disposition, evidence)), 1, (disposition, evidence))

    def test_a_test_that_cargo_does_not_run_is_no_evidence(self):
        library = pathlib.Path("crates/store/src/lib.rs")
        runs = [(library, {"claim::tests::claims"}, {"claim::tests::later"})]
        self.assertEqual(self.with_evidence("ported", f"{RUST}::claims", runs), [])
        self.assertEqual(len(self.with_evidence("ported", f"{RUST}::later", runs)), 1)
        for other in [
            [],
            [(library, {"finish::tests::claims"}, set())],
            [(library, {"claim::tests::claims"}, {"claim::tests::slow::claims"})],
            [(pathlib.Path("crates/other/src/lib.rs"), {"claim::tests::claims"}, set())],
        ]:
            self.assertEqual(len(self.with_evidence("ported", f"{RUST}::claims", other)), 1, other)

    def test_a_test_that_no_job_runs_is_no_evidence(self):
        def problems():
            return len(self.with_evidence("blackbox", "conformance/console/claim_test.go::TestClaims"))

        def target(command, needs=""):
            self.write("Makefile", f"TAG := browser\n\nall: test-browser\ntest-browser: {needs}## Opens it.\n\t{command}\n")

        every, whole = self.root / ".github/workflows/ci.yml", "$(GO) test -tags=$(TAG) -run '^TestClaims$$' ./conformance/console/"
        for condition, runs in [("unix", True), ("windows", False), ("!browser", True), ("linux && (browser || slow)", False)]:
            self.write("conformance/console/claim_test.go", f"//go:build {condition}\n\n{CLAIMS}")
            self.assertEqual(problems(), 0 if runs else 1, condition)
        target(whole)
        self.assertEqual(problems(), 1, "no workflow makes the target")
        before = every.read_text()
        self.write(".github/workflows/ci.yml", before + "      # make test-browser\n")
        self.assertEqual(problems(), 1, "a remark makes nothing")
        for made in ("test-browser", "all"):
            self.write(".github/workflows/ci.yml", before + f"      - run: make {made}\n")
            self.assertEqual(problems(), 0, made)
        for changed in [("-tags=$(TAG) ", ""), ("TestClaims", "TestConsole"), ("/console/", "/"), ("$(GO) test", "echo")]:
            target(whole.replace(*changed))
            self.assertEqual(problems(), 1, changed)
        target(whole.replace("/console/", "/..."))
        self.assertEqual(problems(), 0)

    def test_a_row_cannot_get_lost(self):
        self.rows("store", [GO, "open", ""])
        self.assertEqual(len(matrix.check()), 1)
        self.rows("store", [GO, "open", ""], [GO_TEST, "open", ""])
        self.rows("raft", [RAFT[0], "open", ""])
        self.assertEqual(len(matrix.check()), 1)

    def test_the_source_of_an_open_row_cannot_go(self):
        matrix.upstream_rows, before = (lambda module: RAFT), matrix.upstream_rows
        self.addCleanup(lambda: setattr(matrix, "upstream_rows", before))
        (self.root / GO).unlink()
        self.git_add()
        self.assertEqual(self.update(), 1)
        self.assertEqual(len(matrix.check()), 1)
        self.rows("store", [GO, "n/a", "nothing has used it"], [GO_TEST, "open", ""])
        self.assertEqual(self.update(), 0)
        self.assertEqual(matrix.check(), [])


if __name__ == "__main__":
    unittest.main()
