#!/usr/bin/env python3
"""The rules of the Go server that a test from the outside does not see.

port/gap/<unit>.md lists them for the units of port/units.toml, in words, and is written by
hand. Each rule is one line that begins with "- " and names in backquotes where it is, as
`file.go::Type.Method`, and the tests of the inside that protect it, as `file_test.go::Test`.
Whoever ports the unit adds to the end of the line the tests in Rust that protect the rule
there, as in the matrix, or says why there is nothing to test:

  ... `file_test.go::Test` Rust: `crates/name/src/file/tests.rs::test`
  ... `file_test.go::Test` Rust: none -- the reason

The last line of a list says how many rules it has, `Rules: 12.`, so that none goes unnoticed.

This program finds the places, and keeps the lists true:

  gap.py --inside PACKAGE...   run every test of a package by itself, and note what it reaches
  gap.py --uncovered UNIT      the code of a unit that no suite from the outside reaches, and
                               which tests of the inside do; needs the profile of measure.sh
  gap.py --reached [UNIT]      the rules whose code such a suite reaches by now, as the named
                               tests do. It says that the code ran, not that somebody looked
  gap.py --check               every place and every test that a list names exists, the list has as
                               many rules as it says, and a unit with `done = true` in units.toml
                               has a test in Rust for every rule
  gap.py --compiled            as --check, and Cargo runs every test in Rust that a list names
  gap.py --status              how many rules each list has, by heading

The profiles are in $GAP_DIR, target/gap by default.
"""

import collections
import concurrent.futures
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent
WORK = pathlib.Path(os.environ.get("GAP_DIR", ROOT / "target" / "gap"))
MODULE = "github.com/osvaldoandrade/codeq/"
# Others build on the same machine.
JOBS = int(os.environ.get("GAP_JOBS", "3"))

sys.path.insert(0, str(HERE.parent))
import matrix  # noqa: E402

FUNCTION = re.compile(r"^func (?:\((?:\w+ )?\*?(\w+)(?:\[[^\]]*\])?\) )?(\w+)")
BLOCK = re.compile(r"^(\S+?\.go):(\d+)\.(\d+),(\d+)\.(\d+) (\d+) (\d+)$")
# What `go test` runs: a helper in a file of tests protects nothing by itself.
TEST = re.compile(r"(?:Test(?!Main$)|Fuzz|Example|Benchmark)(?![a-z])")
ANCHOR = re.compile(r"`([\w/.-]+\.go)::([\w.]+)`")
RUST = re.compile(r"`([\w/.-]+\.rs::\w+)`")
# A file of Go or Rust, in whatever form. Shown defects are no Go for the compiler.
FILE = re.compile(r"[\w/.-]*\.(?:go|rs)\b(?!\.txt)[:\w.]*")
COUNT = re.compile(r"Rules: (\d+)\.")
# What looks like a rule to a reader, and not to rules().
ALMOST = re.compile(r"\s+[-*+] |[*+] |-\S|\s*\d+[.)] ")
# What only passes an error on, as it is or with words around it.
PASSED_ON = re.compile(r"^\{?\s*(?:return (?:[\w.{}\[\]\"&]+, )*(?:\w*[eE]rr|fmt\.Errorf\(.*%w.*\))\s*)\}?$", re.S)


def functions(path):
    """Returns the functions of a Go file as (first line, last line, name)."""
    lines = (ROOT / path).read_text().splitlines()
    found = []
    for number, line in enumerate(lines, 1):
        match = FUNCTION.match(line)
        if not match:
            continue
        name = ".".join(part for part in match.groups() if part)
        last = number
        if not (line.rstrip().endswith("}") and line.count("{") == line.count("}")):
            last = next(n for n in range(number, len(lines) + 1) if lines[n - 1].startswith("}"))
        found.append((number, last, name))
    return found


def profile(path):
    """Returns the blocks of a coverage profile, and whether each was reached."""
    reached = {}
    for line in pathlib.Path(path).read_text().splitlines():
        match = BLOCK.match(line)
        if match:
            file, *place, statements, count = match.groups()
            key = (file.removeprefix(MODULE), *map(int, place), int(statements))
            reached[key] = reached.get(key, False) or count != "0"
    return reached


def inside(package):
    """Runs each test of a package in a process of its own, with a profile of its own."""
    package = package.removeprefix("./").strip("/")
    target = WORK / "inside"
    target.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as scratch:
        binary = f"{scratch}/package.test"
        build = ["go", "test", "-c", "-covermode=set", "-coverpkg=./internal/...,./pkg/...", "-o", binary, f"./{package}"]
        subprocess.run(build, cwd=ROOT, check=True)
        listed = subprocess.run([binary, "-test.list", "^Test"], cwd=ROOT / package, capture_output=True, text=True, check=True)
        tests = [name for name in listed.stdout.split() if name.startswith("Test")]

        def run(name):
            out = f"{scratch}/{name}.out"
            ended = subprocess.run(
                [binary, "-test.short", "-test.timeout=5m", f"-test.run=^{name}$", f"-test.coverprofile={out}"],
                cwd=ROOT / package, capture_output=True, text=True, check=False,
            )
            blocks = [key for key, hit in profile(out).items() if hit] if os.path.exists(out) else []
            pathlib.Path(out).unlink(missing_ok=True)
            return name, blocks, ended.returncode

        number, reached, failed = {}, {}, []
        with concurrent.futures.ThreadPoolExecutor(JOBS) as pool:
            for name, blocks, status in pool.map(run, tests):
                reached[name] = [number.setdefault(block, len(number)) for block in blocks]
                if status != 0:
                    failed.append(name)
    data = {"package": package, "blocks": list(number), "tests": reached}
    (target / f"{package.replace('/', '-')}.json").write_text(json.dumps(data))
    print(f"{package}: {len(tests)} tests, {len(number)} blocks; failed alone: {', '.join(failed) or 'none'}")


def inside_tests():
    """Returns the tests of the inside that reach each block, those that reach least first."""
    by_block, size = {}, {}
    for path in sorted((WORK / "inside").glob("*.json")):
        data = json.loads(path.read_text())
        blocks = [tuple(block) for block in data["blocks"]]
        for test, numbers in data["tests"].items():
            name = f"{data['package']}::{test}"
            size[name] = len(numbers)
            for number in numbers:
                by_block.setdefault(blocks[number], []).append(name)
    for tests in by_block.values():
        tests.sort(key=lambda name: (size[name], name))
    return by_block


def outside():
    path = WORK / "outside.out"
    if not path.exists():
        sys.exit(f"{path} does not exist: run port/gap/measure.sh")
    return profile(path)


def text_of(block):
    """Returns the source of a block."""
    file, first, left, last, right, _ = block
    lines = (ROOT / file).read_text().splitlines()[first - 1:last]
    lines[-1] = lines[-1][:right - 1]
    lines[0] = lines[0][left - 1:]
    return "\n".join(lines)


def files_of(unit):
    every = matrix.units()
    if unit not in [u["name"] for u in every]:
        sys.exit(f"there is no unit {unit}")
    listed = subprocess.run(["git", "ls-files", "*.go"], cwd=ROOT, capture_output=True, text=True, check=True)
    source = [p for p in listed.stdout.split() if not p.endswith("_test.go") and not p.startswith(("conformance/", "port/"))]
    return [path for path in source if matrix.owner(path, every)["name"] == unit]


def uncovered(unit):
    reached, tests = outside(), inside_tests()
    missing, total, passed_on = 0, 0, 0
    for path in files_of(unit):
        blocks = sorted(block for block in reached if block[0] == path)
        total += len(blocks)
        for first, last, name in functions(path):
            mine = [b for b in blocks if first <= b[1] <= last]
            gone = [b for b in mine if not reached[b]]
            missing += len(gone)
            telling = [b for b in gone if not PASSED_ON.match(text_of(b).strip())]
            passed_on += len(gone) - len(telling)
            if not telling:
                continue
            print(f"{path}::{name}  {len(gone)} of {len(mine)} blocks")
            for block in telling:
                code = " ".join(text_of(block).strip("{} \n\t").split())
                by = tests.get(block, [])
                who = ", ".join(t.rpartition("::")[2] for t in by[:3]) or "no test of the inside"
                print(f"  {block[1]:5}  {code[:110]}\n         {len(by)}: {who}")
    print(f"{unit}: {missing} of {total} blocks are not reached from the outside, {passed_on} of these only pass an error on")


def rules(unit=None):
    """Yields the rules of the lists: the file, the line, the heading, the text and its anchors."""
    for path in sorted(HERE.glob("*.md")):
        if unit and path.stem != unit:
            continue
        heading = ""
        for number, line in enumerate(path.read_text().splitlines(), 1):
            if line.startswith("## "):
                heading = line[3:]
            elif line.startswith("- "):
                yield path, number, heading, line, ANCHOR.findall(line)


def ported(line):
    """Splits a rule into what it says of Go, and what the one who ports it has added, or None."""
    go, added, rust = line.partition(" Rust: ")
    return go, rust if added else None


def missing_in_rust(rust, done, look):
    """Yields what is wrong with the part of a rule about Rust. `done` is whether the unit is."""
    if rust is None:
        if done:
            yield "the unit is done, and the rule names no test in Rust"
        return
    items, (none, _, why) = RUST.findall(rust), rust.partition(" -- ")
    if none.strip() == "none":
        if len(why.strip()) < 10:
            yield "say after 'Rust: none -- ' why there is nothing to test"
        return
    if not items:
        yield "names no test after 'Rust:'"
    yield from filter(None, (look.problem(item, "ported") for item in items))


def check(targets=None):
    """Returns what is wrong. `targets` is what Cargo runs, if somebody has asked for it."""
    units = {unit["name"]: unit for unit in matrix.units()}
    found = [f"{path.name} belongs to no unit" for path in sorted(HERE.glob("*.md")) if path.stem not in units]
    look, known = matrix.Evidence(targets), {}

    def names(file):
        if file not in known:
            known[file] = {name for _, _, name in functions(file)} if (ROOT / file).is_file() else None
        return known[file]

    numbers = set()
    for path, number, _, line, anchors in rules():
        where = f"{path.name}:{number}"
        numbers.add((path, number))
        go, rust = ported(line)
        for other in FILE.findall(RUST.sub("", ANCHOR.sub("", line))):
            found.append(f"{where}: {other} is written in another form than `file.go::Name`")
        tests = [file for file, _ in anchors if file.endswith("_test.go")]
        if len(tests) == len(anchors):
            found.append(f"{where}: says not where the rule is")
        if not tests and "no test" not in go:
            found.append(f"{where}: names no test, and does not say that there is none")
        for file, name in anchors:
            if names(file) is None:
                found.append(f"{where}: {file} does not exist")
            elif name not in names(file):
                found.append(f"{where}: {file} has no {'test' if file in tests else 'function'} {name}")
            elif file in tests and not TEST.match(name):
                found.append(f"{where}: {name} in {file} is no test")
        done = units.get(path.stem, {}).get("done")
        found += [f"{where}: {problem}" for problem in missing_in_rust(rust, done, look)]
    for path in sorted(HERE.glob("*.md")):
        lines, here = path.read_text().splitlines(), sum(path == of for of, _ in numbers)
        says = COUNT.fullmatch(lines[-1]) if lines else None
        if not says or int(says[1]) != here:
            found.append(f"{path.name}: has {here} rules, and its last line {'says ' + says[1] if says else 'does not say so'}")
        for number, line in enumerate(lines, 1):
            if (path, number) not in numbers and (ALMOST.match(line) or any(":" in file for file in FILE.findall(line))):
                found.append(f"{path.name}:{number}: a rule is one line that begins with '- '")
    return found


def reached_rules(unit=None):
    """Compares, in the functions that a rule names, what its tests reach with what the suites reach."""
    hit, tests = outside(), inside_tests()
    # Of some code the profile knows nothing: it is not built here, or it has no statement.
    counted = {"reached": 0, "in part": 0, "not": 0, "unknown": 0}
    for path, number, _, line, anchors in rules(unit):
        named = {f"{file.rpartition('/')[0]}::{test}" for file, test in anchors if file.endswith("_test.go")}
        blocks = set()
        for file, name in anchors:
            if file.endswith("_test.go"):
                continue
            spans = [(first, last) for first, last, n in functions(file) if n == name]
            blocks |= {b for b in hit if b[0] == file and any(first <= b[1] <= last for first, last in spans)}
        wanted = {b for b in blocks if named & set(tests.get(b, []))} or blocks
        got = sum(hit[b] for b in wanted)
        verdict = "unknown" if not wanted else "reached" if got == len(wanted) else "in part" if got else "not"
        counted[verdict] += 1
        print(f"{verdict:8} {got:3} of {len(wanted):3}  {path.name}:{number}  {ANCHOR.sub('', ported(line)[0])[2:112]}")
    print(", ".join(f"{verdict}: {n}" for verdict, n in counted.items()))


def status():
    counted, in_rust = {}, collections.Counter()
    for path, _, heading, line, _ in rules():
        counted.setdefault(path.stem, {}).setdefault(heading, 0)
        counted[path.stem][heading] += 1
        in_rust[path.stem] += ported(line)[1] is not None
    for unit, headings in counted.items():
        by = ", ".join(f"{h}: {n}" for h, n in headings.items())
        print(f"{unit:20} {sum(headings.values()):4}, in Rust {in_rust[unit]:4}  {by}")
    print(f"{'total':20} {sum(sum(h.values()) for h in counted.values()):4}, in Rust {in_rust.total():4}")


def main(arguments):
    match arguments:
        case ["--inside", *packages] if packages:
            for package in packages:
                inside(package)
        case ["--uncovered", unit]:
            uncovered(unit)
        case ["--reached", *unit] if len(unit) < 2:
            reached_rules(*unit)
        case ["--check"] | ["--compiled"]:
            found = check(matrix.compiled() if arguments == ["--compiled"] else None)
            print("\n".join(found) or "the lists are in order")
            return 1 if found else 0
        case ["--status"]:
            status()
        case _:
            print(__doc__)
            return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
