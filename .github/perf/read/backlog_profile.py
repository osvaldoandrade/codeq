"""Compares the CPU profiles of TestPerfBacklogStore of base and head (the turn with a
profile of the part ids), by what the samples were doing: planting the backlog,
claiming and completing it, or the work of the store in the background.

    python3 -I backlog_profile.py <artifact perf-ids-x>...
"""
import collections
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import split  # noqa: E402
from funcs import name  # noqa: E402


def load(artifact, build):
    with open(os.path.join(artifact, "logs", "ids", "backlog-store", build + "-r0.log"), encoding="utf-8", errors="replace") as f:
        text = f.read()
    planted = sum(float(x) for x in re.findall(r"phase=plant tasks=(\d+)", text))
    claimed = sum(float(x) for x in re.findall(r"phase=claims tasks=(\d+)", text))
    types, samples = split.raw(os.path.join(artifact, "profiles", "ids", "backlog-store", build + ".cpu.pb.gz"))
    at = types.index("cpu/nanoseconds")
    phases = collections.Counter()
    cum = {"claims": collections.Counter(), "plant": collections.Counter(), "background": collections.Counter()}
    for values, frames in samples:
        names = [name(f) for f in frames]
        if any("backlogStore).consume" in n for n in names):
            phase, per = "claims", claimed
        elif any("backlogStore).plant" in n for n in names):
            phase, per = "plant", planted
        else:
            phase, per = "background", planted + claimed
        phases[phase] += values[at] / 1e3 / per
        for n in set(names):
            cum[phase][n] += values[at] / 1e3 / per
    return phases, cum, planted, claimed


def main(artifacts):
    runs = [(load(a, "base"), load(a, "head")) for a in artifacts]
    for b, h in runs:
        print(f"claimed {b[3]:.0f} and {h[3]:.0f}; us for a task, base and head:",
              ", ".join(f"{p} {b[0][p]:.2f} {h[0][p]:.2f} ({h[0][p] / b[0][p]:.1%})" for p in ("claims", "plant", "background")))
    for phase in ("claims", "plant", "background"):
        names = set()
        for b, h in runs:
            names |= set(b[1][phase]) | set(h[1][phase])
        rows = []
        for n in names:
            diffs = [h[1][phase].get(n, 0) - b[1][phase].get(n, 0) for b, h in runs]
            if all(d > 0 for d in diffs) or all(d < 0 for d in diffs):
                rows.append((min(diffs, key=abs), diffs, [b[1][phase].get(n, 0) for b, h in runs], n))
        print(f"\n{phase}: cumulative us for a task, the differences of the runners, and base")
        for least, diffs, base, n in sorted(rows, key=lambda r: -abs(r[0]))[:16]:
            print(f"  [{' '.join(f'{d:+.3f}' for d in diffs)}]  base [{' '.join(f'{b:.3f}' for b in base)}]  {n[:105]}")


if __name__ == "__main__":
    main(sys.argv[1:])
