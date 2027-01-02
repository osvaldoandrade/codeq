#!/usr/bin/env python3
"""The traceability matrix: where each file and each test of the Go server has gone.

port/matrix/<unit>.csv has a row for every Go file and test that a unit of port/units.toml owns:

  go           the file, or file::Test
  disposition  open        nobody has looked at it yet
               blackbox    a test in Go checks it on a running server; evidence: file::Test
               ported      a test or a file in Rust does the same; evidence: file, or file::test
               covered-by  a test in Rust checks the rule in another way; evidence: file::test, and why
               n/a         there is nothing to port; evidence: the reason
  evidence     several are separated by a blank; what follows " -- " is a remark

  matrix.py --update            add what is new in Go, and drop what is gone
  matrix.py --check             every row is there once, and its evidence exists
  matrix.py --complete [UNIT]   as --check, and no row is open
  matrix.py --list UNIT         the open rows of a unit
  matrix.py --status            how many rows of each unit are open
"""

import csv
import fnmatch
import pathlib
import re
import subprocess
import sys
import tomllib

PORT = pathlib.Path(__file__).resolve().parent
ROOT = PORT.parent
MATRIX = PORT / "matrix"
HEADER = ["go", "disposition", "evidence"]
DISPOSITIONS = {"open", "blackbox", "ported", "covered-by", "n/a"}

GO_TEST = re.compile(r"^func ((?:Test|Fuzz|Benchmark|Example)\w*)\(", re.M)
RUST_TEST = re.compile(r"#\[(?:[\w:]+::)?test\b[^\]]*\]\s*(?:#\[[^\]]*\]\s*)*(?:async\s+)?fn\s+(\w+)")
RUST_PROPERTY = re.compile(r"^\s*fn\s+(\w+)\s*\([^)]*\bin\b", re.M)


def units():
    return tomllib.loads((PORT / "units.toml").read_text())["unit"]


def owner(path, every):
    """Returns the unit of a Go file, as units.toml says."""
    names = [path]
    if path.endswith("_test.go"):
        for unit in every:
            if any(fnmatch.fnmatch(path, pattern) for pattern in unit.get("tests", [])):
                return unit
        # foo_bar_test.go goes with foo_bar.go, or else with foo.go.
        directory, _, stem = path.removesuffix("_test.go").rpartition("/")
        parts = stem.split("_")
        names = [f"{directory}/{'_'.join(parts[:n])}.go" for n in range(len(parts), 0, -1)]
    for name in names:
        for unit in every:
            if name in unit["files"]:
                return unit
    for unit in every:
        if any(p.endswith("/") and path.startswith(p) for p in unit["files"]):
            return unit
    sys.exit(f"{path} belongs to no unit of units.toml")


def go_rows():
    """Returns the rows that the Go sources ask for, by unit."""
    every = units()
    rows = {unit["name"]: [] for unit in every}
    listed = subprocess.run(
        ["git", "ls-files", "*.go"], cwd=ROOT, capture_output=True, text=True, check=True
    )
    for path in listed.stdout.split():
        # What the port adds in Go itself is no source of it.
        if path.startswith(("conformance/", "port/")):
            continue
        name = owner(path, every)["name"]
        if path.endswith("_test.go"):
            tests = GO_TEST.findall((ROOT / path).read_text())
            rows[name] += [f"{path}::{test}" for test in tests if test != "TestMain"]
        else:
            rows[name].append(path)
    return rows


def upstream_rows(module):
    """Returns the rows of a module that is not in the repository."""
    name, version = module.split("@")
    found = subprocess.run(
        ["go", "list", "-m", "-f", "{{.Dir}}", f"{name}@{version}"],
        cwd=ROOT, capture_output=True, text=True, check=True,
    )
    directory, rows = pathlib.Path(found.stdout.strip()), []
    for path in sorted(directory.glob("*.go")):
        label = f"{module}/{path.name}"
        if path.name.endswith("_test.go"):
            tests = GO_TEST.findall(path.read_text())
            rows += [f"{label}::{test}" for test in tests if test != "TestMain"]
        else:
            rows.append(label)
    return rows


def read(name):
    path = MATRIX / f"{name}.csv"
    if not path.exists():
        return []
    with path.open(newline="") as file:
        rows = list(csv.reader(file))
    if not rows or rows[0] != HEADER or any(len(row) != len(HEADER) for row in rows):
        sys.exit(f"{path.relative_to(ROOT)}: want the columns {', '.join(HEADER)}")
    return rows[1:]


def update():
    MATRIX.mkdir(exist_ok=True)
    wanted = go_rows()
    # By file, whatever the unit: a row that moves to another unit keeps its evidence.
    known = {row[0]: row[1:] for unit in units() for row in read(unit["name"])}
    for unit in units():
        name = unit["name"]
        if "upstream" in unit:
            wanted[name] = upstream_rows(unit["upstream"])
        fresh = ["n/a", unit["reason"]] if "reason" in unit else ["open", ""]
        with (MATRIX / f"{name}.csv").open("w", newline="") as file:
            writer = csv.writer(file, lineterminator="\n")
            writer.writerow(HEADER)
            writer.writerows([go, *known.get(go, fresh)] for go in sorted(wanted[name]))
    for gone in sorted(known.keys() - {go for rows in wanted.values() for go in rows}):
        print(f"dropped {gone} {' '.join(known[gone])}")


class Evidence:
    """Looks up files and tests, and reads each file once."""

    def __init__(self):
        self.tests = {}

    def problem(self, item, suffixes):
        path, _, test = item.partition("::")
        if not path.endswith(suffixes):
            return f"{path} is no {' or '.join(suffixes)} file"
        if path not in self.tests:
            file = ROOT / path
            text = file.read_text() if file.is_file() else None
            pattern = [GO_TEST] if path.endswith(".go") else [RUST_TEST, RUST_PROPERTY]
            self.tests[path] = None if text is None else {n for p in pattern for n in p.findall(text)}
        if self.tests[path] is None:
            return f"{path} does not exist"
        if test and test not in self.tests[path]:
            return f"{path} has no test {test}"
        return None


def problems(name, rows, look):
    for go, disposition, evidence in rows:
        where = f"{name}: {go}"
        items = evidence.partition(" -- ")[0].split()
        if disposition not in DISPOSITIONS:
            yield f"{where}: no disposition {disposition!r}"
        elif disposition == "open":
            if evidence:
                yield f"{where}: an open row has no evidence"
        elif disposition == "n/a":
            if len(evidence) < 10:
                yield f"{where}: say why there is nothing to port"
        elif not items:
            yield f"{where}: {disposition} without evidence"
        else:
            if "::" in go or disposition != "ported":
                yield from (f"{where}: {i} names no test" for i in items if "::" not in i)
            suffixes = (".go",) if disposition == "blackbox" else (".rs",)
            found = (look.problem(item, suffixes) for item in items)
            yield from (f"{where}: {problem}" for problem in found if problem)
            if disposition == "covered-by" and " -- " not in evidence:
                yield f"{where}: say after ' -- ' why the test covers it"


def check(complete=None):
    """Returns what is wrong. `complete` is a unit without open rows, or "" for all units."""
    found, look = [], Evidence()
    wanted = go_rows()
    names = [unit["name"] for unit in units()]
    if complete and complete not in names:
        sys.exit(f"there is no unit {complete}")
    for unit in units():
        name, rows = unit["name"], read(unit["name"])
        keys = [row[0] for row in rows]
        if "upstream" in unit:
            wanted[name] = sorted(set(keys)) or ["the files of " + unit["upstream"]]
        found += [f"{name}: {go} has no row: run matrix.py --update" for go in sorted(set(wanted[name]) - set(keys))]
        found += [f"{name}: {go} is not in the Go sources" for go in sorted(set(keys) - set(wanted[name]))]
        if keys != sorted(set(keys)):
            found.append(f"{name}: the rows are not sorted, or there are two of one")
        found += problems(name, rows, look)
        if complete is not None and complete in ("", name):
            found += [f"{name}: {row[0]} is open" for row in rows if row[1] == "open"]
    extra = {path.stem for path in MATRIX.glob("*.csv")} - set(names)
    return found + [f"matrix/{name}.csv belongs to no unit" for name in sorted(extra)]


def status():
    total = [0, 0]
    for unit in units():
        rows = read(unit["name"])
        is_open = sum(row[1] == "open" for row in rows)
        total = [total[0] + is_open, total[1] + len(rows)]
        print(f"{unit['name']:20} wave {unit.get('wave', '-')}  open {is_open:5} of {len(rows):5}")
    print(f"{'total':20}         open {total[0]:5} of {total[1]:5}")


def main(arguments):
    match arguments:
        case ["--update"]:
            update()
        case ["--status"]:
            status()
        case ["--list", name]:
            print("\n".join(row[0] for row in read(name) if row[1] == "open"))
        case ["--check"] | ["--complete"] | ["--complete", _]:
            complete = None if arguments[0] == "--check" else "".join(arguments[1:])
            found = check(complete)
            print("\n".join(found[:200]) if found else "the matrix is in order")
            return 1 if found else 0
        case _:
            print(__doc__)
            return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
