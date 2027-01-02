#!/usr/bin/env python3
"""The traceability matrix: where each file and each test of the Go server has gone.

port/matrix/<unit>.csv has a row for every Go file and test that a unit of port/units.toml owns:

  go           the file, or file::Test
  disposition  open        nobody has looked at it yet
               blackbox    a test under conformance/ checks it on a server that runs as a
                           process; evidence: file::Test
               ported      a test or a file in Rust does the same; evidence: file, or file::test
               covered-by  a test in Rust checks the rule in another way; evidence: file::test, and why
               n/a         there is nothing to port; evidence: the reason
  evidence     several are separated by a blank; what follows " -- " is a remark

  matrix.py --update            add what is new in Go, and drop what is gone; an open row stays
  matrix.py --check             every row is there once, and its evidence exists
  matrix.py --compiled          as --check, and Cargo runs every test in Rust that is evidence
  matrix.py --complete [UNIT]   as --check, and no row is open
  matrix.py --list UNIT         the open rows of a unit, and what reviews have left to it
  matrix.py --shared            the tests that more than five rows name as evidence
  matrix.py --status            how many rows of each unit are open

A unit with `done = true` in units.toml is merged. --check lets none of its rows be open, and
nothing be left under `also`: what reviews of other units have found for it. Who has done a point
deletes it there.
"""

import collections
import csv
import fnmatch
import hashlib
import json
import pathlib
import re
import subprocess
import sys
import tomllib

PORT = pathlib.Path(__file__).resolve().parent
ROOT = PORT.parent
MATRIX = PORT / "matrix"
HEADER = ["go", "disposition", "evidence"]
# Nothing else runs against a server of either language.
CONFORMANCE = "conformance/"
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


def digest(rows):
    """Returns what units.toml has to say about the rows of a module, so that none gets lost."""
    return hashlib.sha256("\n".join(sorted(rows)).encode()).hexdigest()[:16]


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
        if "upstream" in unit:
            wanted[unit["name"]] = upstream_rows(unit["upstream"])
    gone = sorted(known.keys() - {go for rows in wanted.values() for go in rows})
    lost = [go for go in gone if known[go][0] == "open"]
    if lost:
        print("\n".join(f"{go} is not in the Go sources, and nobody has said where it went" for go in lost))
        return 1
    for unit in units():
        name = unit["name"]
        fresh = ["n/a", unit["reason"]] if "reason" in unit else ["open", ""]
        with (MATRIX / f"{name}.csv").open("w", newline="") as file:
            writer = csv.writer(file, lineterminator="\n")
            writer.writerow(HEADER)
            writer.writerows([go, *known.get(go, fresh)] for go in sorted(wanted[name]))
    for go in gone:
        print(f"dropped {go} {' '.join(known[go])}")
    return 0


def compiled():
    """Returns for each target its first file, the tests that Cargo runs, and those it ignores."""
    command = ["cargo", "test", "--locked", "--workspace", "--all-features", "--no-run", "--message-format=json"]
    built = subprocess.run(command, cwd=ROOT, stdout=subprocess.PIPE, text=True, check=True)

    def names(program, *which):
        listed = subprocess.run(
            [program, "--list", "--format=terse", *which], capture_output=True, text=True, check=True
        )
        return {line.removesuffix(": test") for line in listed.stdout.splitlines() if line.endswith(": test")}

    targets = []
    for message in map(json.loads, built.stdout.splitlines()):
        if message["reason"] == "compiler-artifact" and message["executable"] and message["profile"]["test"]:
            program = message["executable"]
            first = pathlib.Path(message["target"]["src_path"]).relative_to(ROOT)
            ignored = names(program, "--ignored")
            targets.append((first, names(program) - ignored, ignored))
    return targets


class Evidence:
    """Looks up files and tests, and reads each file once."""

    def __init__(self, targets=None):
        self.tests = {}
        self.targets = targets

    def problem(self, item, disposition):
        path, separator, test = item.partition("::")
        if disposition == "blackbox" and not (path.startswith(CONFORMANCE) and path.endswith("_test.go")):
            return f"{path} is no test under {CONFORMANCE}"
        if disposition != "blackbox" and not (path.startswith("crates/") and path.endswith(".rs")):
            return f"{path} is no file in Rust under crates/"
        if path not in self.tests:
            file = ROOT / path
            text = file.read_text() if file.is_file() else None
            pattern = [GO_TEST] if path.endswith(".go") else [RUST_TEST, RUST_PROPERTY]
            self.tests[path] = None if text is None else {n for p in pattern for n in p.findall(text)}
        if self.tests[path] is None:
            return f"{path} does not exist"
        if separator and test not in self.tests[path]:
            return f"{path} has no test {test!r}"
        if test and path.endswith(".rs") and self.targets is not None and not self.runs(path, test):
            return f"cargo test does not run {test} of {path}"
        return None

    def runs(self, path, test):
        def has(names, module):
            parts = (name.split("::") for name in names)
            return any(p[-1] == test and p[: len(module)] == module for p in parts)

        for first, run, ignored in self.targets:
            module = []
            if path != str(first):
                if first.parent not in (file := pathlib.Path(path)).parents:
                    continue
                module = list(file.relative_to(first.parent).with_suffix("").parts)
                module = module[:-1] if module[-1] == "mod" else module
            # A file can have two tests of one name. Nobody can tell which of them is meant.
            if has(run, module) and not has(ignored, module):
                return True
        return False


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
            if len(evidence.strip()) < 10:
                yield f"{where}: say why there is nothing to port"
        elif not items:
            yield f"{where}: {disposition} without evidence"
        else:
            # A file in Go may have become a file in Rust. Only a test proves anything else.
            if "::" in go or disposition != "ported":
                yield from (f"{where}: {i} names no test" for i in items if "::" not in i)
            found = (look.problem(item, disposition) for item in items)
            yield from (f"{where}: {problem}" for problem in found if problem)
            if disposition == "covered-by" and len(evidence.partition(" -- ")[2].strip()) < 10:
                yield f"{where}: say after ' -- ' why the test covers it"


def check(complete=None, targets=None):
    """Returns what is wrong. `complete` is a unit without open rows, or "" for all units."""
    found, look = [], Evidence(targets)
    wanted = go_rows()
    names = [unit["name"] for unit in units()]
    if complete and complete not in names:
        sys.exit(f"there is no unit {complete}")
    for unit in units():
        name, rows = unit["name"], read(unit["name"])
        keys = [row[0] for row in rows]
        if "upstream" in unit:
            wanted[name] = keys
            if digest(keys) != unit["digest"]:
                found.append(f"{name}: rows of {unit['upstream']} are missing or new (digest {digest(keys)})")
        found += [f"{name}: {go} has no row: run matrix.py --update" for go in sorted(set(wanted[name]) - set(keys))]
        found += [f"{name}: {go} is not in the Go sources" for go in sorted(set(keys) - set(wanted[name]))]
        if keys != sorted(set(keys)):
            found.append(f"{name}: the rows are not sorted, or there are two of one")
        found += problems(name, rows, look)
        if unit.get("done") or complete in ("", name):
            found += [f"{name}: still to do: {task}" for task in unit.get("also", [])]
            found += [f"{name}: {row[0]} is open" for row in rows if row[1] == "open"]
    extra = {path.stem for path in MATRIX.glob("*.csv")} - set(names)
    return found + [f"matrix/{name}.csv belongs to no unit" for name in sorted(extra)]


def shared():
    """Returns the tests that many rows name. One test seldom checks that much."""
    rows = [row for unit in units() for row in read(unit["name"]) if row[1] != "n/a"]
    named = collections.Counter(i for row in rows for i in set(row[2].partition(" -- ")[0].split()) if "::" in i)
    return [f"{count:4} {test}" for test, count in named.most_common() if count > 5]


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
            return update()
        case ["--shared"]:
            print("\n".join(shared()) or "no test is the evidence of more than five rows")
        case ["--status"]:
            status()
        case ["--list", name]:
            print("\n".join(row[0] for row in read(name) if row[1] == "open"))
            left = next((unit.get("also", []) for unit in units() if unit["name"] == name), [])
            if left:
                print("".join(f"\nalso: {task}" for task in left))
        case ["--check"] | ["--compiled"] | ["--complete"] | ["--complete", _]:
            complete = "".join(arguments[1:]) if arguments[0] == "--complete" else None
            found = check(complete, compiled() if arguments[0] == "--compiled" else None)
            print("\n".join(found[:200]) if found else "the matrix is in order")
            return 1 if found else 0
        case _:
            print(__doc__)
            return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
