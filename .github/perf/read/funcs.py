"""Compares what two builds spend per task, function by function, from the profiles
of the turns of a full cycle.

    python3 -I funcs.py <artifact perf-node-x> <cycle-counted|cycle-batch> <cpu|allocs|bytes> [<how many>] [<filter>]

For every turn it divides the profile by the tasks of the turn, takes the median of
the turns of each build, and prints the functions whose cost changed the most: flat
(the function itself) and cumulative (with what it calls).
"""
import collections
import os
import re
import statistics
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import split  # noqa: E402

KINDS = {"cpu": ("cpu.pb.gz", "cpu/nanoseconds", 1e-3, "us"), "allocs": ("alloc.pb.gz", "alloc_objects/count", 1, "objects"),
         "bytes": ("alloc.pb.gz", "alloc_space/bytes", 1, "bytes")}


def name(frame):
    """The function of a line of the profile, without its file."""
    return re.sub(r" /\S+:\d+(:\d+)? s=\d+$", "", frame).strip()


def per_task(artifact, figure, kind):
    file, sample, scale, _ = KINDS[kind]
    directory = os.path.join(artifact, "profiles", "node", figure)
    out = {"base": [], "head": []}
    for turn in sorted(os.listdir(directory)):
        m = re.fullmatch(r"(base|head)-r(\d+)", turn)
        log = os.path.join(artifact, "logs", "node", figure, turn + ".log")
        if not m or not os.path.exists(log):
            continue
        with open(log, encoding="utf-8", errors="replace") as f:
            done = re.search(r"completed = (\d+)", f.read())
        if not done:
            continue
        tasks = float(done.group(1))
        types, samples = split.raw(os.path.join(directory, turn, file))
        at = types.index(sample)
        flat, cum = collections.Counter(), collections.Counter()
        for values, frames in samples:
            if not frames or not values[at]:
                continue
            names = [name(f) for f in frames]
            flat[names[-1]] += values[at] * scale / tasks
            for n in set(names):
                cum[n] += values[at] * scale / tasks
            cum["(all) " + split.side(frames)] += values[at] * scale / tasks
            cum["(all)"] += values[at] * scale / tasks
        out[m.group(1)].append((flat, cum))
    return out


def medians(turns, which):
    names = set()
    for t in turns:
        names |= set(t[which])
    return {n: statistics.median(t[which].get(n, 0.0) for t in turns) for n in names}


def main(argv):
    artifact, figure, kind = argv[:3]
    count = int(argv[3]) if len(argv) > 3 else 25
    only = argv[4] if len(argv) > 4 else ""
    turns = per_task(artifact, figure, kind)
    unit = KINDS[kind][3]
    print(f"{os.path.basename(os.path.normpath(artifact))} {figure} {kind}: {len(turns['base'])} turns of base, {len(turns['head'])} of head, {unit} per task")
    for which, title in ((1, "cumulative"), (0, "flat")):
        base, head = medians(turns["base"], which), medians(turns["head"], which)
        rows = [(head.get(n, 0) - base.get(n, 0), base.get(n, 0), head.get(n, 0), n) for n in set(base) | set(head) if only in n]
        print(f"\n{title}: base, head, difference")
        for n in ("(all)", "(all) server", "(all) client", "(all) runtime"):
            if which == 1 and n in base:
                print(f"{base[n]:10.2f} {head[n]:10.2f} {head[n] - base[n]:+9.2f}  {n}")
        rows = [r for r in rows if not r[3].startswith("(all)")]
        for diff, b, h, n in sorted(rows, key=lambda r: -abs(r[0]))[:count]:
            print(f"{b:10.2f} {h:10.2f} {diff:+9.2f}  {n[:150]}")


if __name__ == "__main__":
    main(sys.argv[1:])
