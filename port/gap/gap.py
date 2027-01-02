#!/usr/bin/env python3
"""The rules of the Go server that a test from the outside does not see.

port/gap/<unit>.md lists them for the units of port/units.toml, in words, and is written by
hand. Each rule is one line that begins with "- " and names in backquotes where it is, as
`file.go::Type.Method`, and the tests of the inside that protect it, as `file_test.go::Test`.
This program finds the places, and keeps the lists true:

  gap.py --inside PACKAGE...   run every test of a package by itself, and note what it reaches
  gap.py --uncovered UNIT      the code of a unit that no suite from the outside reaches, and
                               which tests of the inside do; needs the profile of measure.sh
  gap.py --reached [UNIT]      the rules whose code such a suite reaches by now, as the named
                               tests do. It says that the code ran, not that somebody looked
  gap.py --check               every place and every test that a list names exists
  gap.py --status              how many rules each list has, by heading

The profiles are in $GAP_DIR, target/gap by default.
"""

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
ANCHOR = re.compile(r"`([\w/.-]+\.go)::([\w.]+)`")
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


def check():
    names = {unit["name"] for unit in matrix.units()}
    problems = [f"{path.name} belongs to no unit" for path in HERE.glob("*.md") if path.stem not in names]
    look, known = matrix.Evidence(), {}
    for path, number, _, line, anchors in rules():
        where = f"{path.name}:{number}"
        places = [(file, name) for file, name in anchors if not file.endswith("_test.go")]
        if not places:
            problems.append(f"{where}: says not where the rule is")
        if len(places) == len(anchors) and "no test" not in line:
            problems.append(f"{where}: names no test, and does not say that there is none")
        for file, name in anchors:
            if file.endswith("_test.go"):
                wrong = look.problem(f"{file}::{name}", (".go",))
                problems += [f"{where}: {wrong}"] if wrong else []
                continue
            if file not in known:
                known[file] = {n for _, _, n in functions(file)} if (ROOT / file).is_file() else None
            if known[file] is None:
                problems.append(f"{where}: {file} does not exist")
            elif name not in known[file]:
                problems.append(f"{where}: {file} has no function {name}")
    print("\n".join(problems) or "the lists are in order")
    return 1 if problems else 0


def reached_rules(unit=None):
    """Compares, in the functions that a rule names, what its tests reach with what the suites reach."""
    hit, tests = outside(), inside_tests()
    counted = {"reached": 0, "in part": 0, "not": 0}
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
        verdict = "reached" if got == len(wanted) else "in part" if got else "not"
        counted[verdict] += 1
        print(f"{verdict:8} {got:3} of {len(wanted):3}  {path.name}:{number}  {ANCHOR.sub('', line)[2:112]}")
    print(", ".join(f"{verdict}: {n}" for verdict, n in counted.items()))


def status():
    counted = {}
    for path, _, heading, _, _ in rules():
        counted.setdefault(path.stem, {}).setdefault(heading, 0)
        counted[path.stem][heading] += 1
    for unit, headings in counted.items():
        print(f"{unit:20} {sum(headings.values()):4}  " + ", ".join(f"{h}: {n}" for h, n in headings.items()))
    print(f"{'total':20} {sum(sum(h.values()) for h in counted.values()):4}")


def main(arguments):
    match arguments:
        case ["--inside", *packages] if packages:
            for package in packages:
                inside(package)
        case ["--uncovered", unit]:
            uncovered(unit)
        case ["--reached", *unit] if len(unit) < 2:
            reached_rules(*unit)
        case ["--check"]:
            return check()
        case ["--status"]:
            status()
        case _:
            print(__doc__)
            return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
