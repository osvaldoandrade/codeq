"""Lists the functions whose cost for an operation differs between base and head in the
same direction on every runner given, from one profiled turn (round 0) of a figure.

    python3 -I agree.py <figure> <pattern of the count in the log> <artifact>...

The count is the sum of the numbers that the pattern finds in the log of the turn.
"""
import collections
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import split  # noqa: E402
from funcs import name  # noqa: E402


def per_op(artifact, group, figure, build, pattern):
    with open(os.path.join(artifact, "logs", group, figure, build + "-r0.log"), encoding="utf-8", errors="replace") as f:
        count = sum(float(x) for x in re.findall(pattern, f.read()))
    types, samples = split.raw(os.path.join(artifact, "profiles", group, figure, build + ".cpu.pb.gz"))
    at = types.index("cpu/nanoseconds")
    flat, cum = collections.Counter(), collections.Counter()
    for values, frames in samples:
        if not frames:
            continue
        names = [name(f) for f in frames]
        flat[names[-1]] += values[at] / 1e3 / count
        for n in set(names):
            cum[n] += values[at] / 1e3 / count
        cum["(all)"] += values[at] / 1e3 / count
    return flat, cum, count


def main(argv):
    figure, pattern, artifacts = argv[0], argv[1], argv[2:]
    group = "ids" if figure.startswith("backlog") else "cluster" if figure == "tls" else "node"
    runs = [(per_op(a, group, figure, "base", pattern), per_op(a, group, figure, "head", pattern)) for a in artifacts]
    print("operations, base and head:", ", ".join(f"{b[2]:.0f} {h[2]:.0f} ({h[2] / b[2]:.1%})" for b, h in runs))
    for which, title in ((1, "cumulative"), (0, "flat")):
        names = set()
        for b, h in runs:
            names |= set(b[which]) | set(h[which])
        rows = []
        for n in names:
            diffs = [h[which].get(n, 0) - b[which].get(n, 0) for b, h in runs]
            if all(d > 0 for d in diffs) or all(d < 0 for d in diffs):
                rows.append((min(diffs, key=abs), diffs, [b[which].get(n, 0) for b, h in runs], n))
        print(f"\n{title}, us for an operation: the smallest difference of the runners, the differences, base")
        for least, diffs, base, n in sorted(rows, key=lambda r: -abs(r[0]))[:22]:
            print(f"{least:+8.3f}  [{' '.join(f'{d:+.3f}' for d in diffs)}]  base [{' '.join(f'{b:.3f}' for b in base)}]  {n[:110]}")


if __name__ == "__main__":
    main(sys.argv[1:])
