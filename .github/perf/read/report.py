"""Turns the values that collect.py and split.py wrote into the tables of RESULTS.md.

    python3 -I report.py <values.jsonl>... <directory for the tables>

For each figure and each runner it takes the median of the turns of base and of
head. A table shows the geometric mean of those medians over the runners, head as a
percentage of base (which is then the geometric mean of the runners' percentages;
and the lowest and the highest of them), and the spread: on a runner, the distance between the fastest
and the slowest turn of a build as a share of its median, the larger of the two
builds; the table has the median of the runners.

A figure is marked worse or better when, on at least two runners, head differs
from base by more than that runner's spread, in the same direction.
"""
import collections
import json
import os
import statistics
import sys

HIGHER = ("tasks/s", "creates/s", "1/s")
LOWER = ("us", "ms", "kB", "ns/op", "B/op", "allocs/op", "p50-ms", "p99-ms", "create-p99-ms", "B/task", "reads/task")


def direction(metric, unit):
    """+1 when more is better, -1 when less is better, 0 when it is neither."""
    if unit in HIGHER:
        return 1
    if unit in LOWER or "allocations" in metric or "reads/task" in metric or metric.endswith("_s"):
        return -1
    return 0


def load(paths):
    values = collections.defaultdict(lambda: collections.defaultdict(lambda: {"base": [], "head": []}))
    units, machines, failed, syncs = {}, [], [], []
    for path in paths:
        with open(path, encoding="utf-8") as f:
            for line in f:
                v = json.loads(line)
                if v["kind"] == "value":
                    key = (v["group"], v["figure"], v["metric"])
                    values[key][v["runner"]][v["build"]].append(v["value"])
                    units[key] = v["unit"]
                elif v["kind"] == "machine":
                    machines.append(v)
                elif v["kind"] == "failed":
                    failed.append(v)
                elif v["kind"] == "syncs":
                    syncs.append(v)
    return values, units, machines, failed, syncs


def number(x):
    if x is None:
        return "–"
    a = abs(x)
    if a >= 100:
        return f"{x:,.0f}"
    if a >= 10:
        return f"{x:.1f}"
    if a >= 1:
        return f"{x:.2f}"
    return f"{x:.3g}"


def spread(turns):
    m = statistics.median(turns)
    return (max(turns) - min(turns)) / m if m and len(turns) > 1 else 0.0


class Figure:
    """One figure over all runners."""

    def __init__(self, key, runners, unit):
        self.key, self.unit = key, unit
        self.sign = direction(key[2], unit)
        self.rows = []  # (runner, median of base, median of head, ratio, spread, number of turns)
        for runner in sorted(runners):
            base, head = runners[runner]["base"], runners[runner]["head"]
            if not base or not head:
                continue
            mb, mh = statistics.median(base), statistics.median(head)
            self.rows.append((runner, mb, mh, mh / mb if mb else None, max(spread(base), spread(head)), min(len(base), len(head))))
        self.ok = bool(self.rows)
        if not self.ok:
            return
        ratios = [r[3] for r in self.rows if r[3] is not None]
        if all(r[1] > 0 and r[2] > 0 for r in self.rows):
            # The geometric mean: head / base of the means is the mean of the runners' head / base.
            self.base = statistics.geometric_mean(r[1] for r in self.rows)
            self.head = statistics.geometric_mean(r[2] for r in self.rows)
            self.ratio = self.head / self.base
        else:
            self.base = statistics.median(r[1] for r in self.rows)
            self.head = statistics.median(r[2] for r in self.rows)
            self.ratio = statistics.median(ratios) if ratios else None
        self.low, self.high = (min(ratios), max(ratios)) if ratios else (None, None)
        self.spread = statistics.median(r[4] for r in self.rows)
        self.turns = min(r[5] for r in self.rows)
        beyond = [(r[3] - 1) for r in self.rows if r[3] is not None and abs(r[3] - 1) > r[4]]
        up, down = sum(1 for b in beyond if b > 0), sum(1 for b in beyond if b < 0)
        self.verdict = ""
        need = 2 if len(self.rows) >= 2 else 1
        if self.ratio is not None and self.turns >= 2:
            # A figure that is neither good nor bad, a count of compactions for
            # example, is only said to be more or less.
            if up >= need and self.ratio > 1:
                self.verdict = {1: "better", -1: "worse", 0: "more"}[self.sign]
            elif down >= need and self.ratio < 1:
                self.verdict = {1: "worse", -1: "better", 0: "less"}[self.sign]

    def cells(self):
        pct = "–" if self.ratio is None else f"{self.ratio:.1%}" if self.verdict and abs(self.ratio - 1) < 0.02 else f"{self.ratio:.0%}"
        span = "–" if self.low is None else f"{self.low:.0%} to {self.high:.0%}"
        return [number(self.base), number(self.head), pct, span, f"{self.spread:.0%}", self.verdict]


def table(values, units, rows, first="Figure"):
    """rows are (label, key). Returns the lines of a table and its figures."""
    out = [f"| {first} | base | head | head / base | on the runners | spread | |", "| --- | ---: | ---: | ---: | ---: | ---: | --- |"]
    figures = []
    for label, key in rows:
        if key not in values:
            out.append(f"| {label} | – | – | – | – | – | not measured |")
            continue
        f = Figure(key, values[key], units[key])
        if not f.ok:
            out.append(f"| {label} | – | – | – | – | – | not measured |")
            continue
        f.label = label
        figures.append(f)
        out.append("| " + " | ".join([label] + f.cells()) + " |")
    return out, figures


def write(directory, name, lines):
    with open(os.path.join(directory, name + ".md"), "w", encoding="utf-8") as f:
        f.write("\n".join(lines) + "\n")


def main(argv):
    *paths, directory = argv
    os.makedirs(directory, exist_ok=True)
    values, units, machines, failed, syncs = load(paths)
    flagged, shown = [], []

    def emit(name, rows, first="Figure", count=True):
        lines, figures = table(values, units, rows, first)
        write(directory, name, lines)
        if count:
            flagged.extend((name, f) for f in figures if f.verdict)
            shown.extend(figures)
        return figures

    def keys(group, figure=None, metric=None):
        return sorted(k for k in values if k[0] == group and (figure is None or k[1] == figure) and (metric is None or k[2] == metric))

    # 1. docs/performance.md
    emit("single", [("Single node over gRPC, tasks/s", ("node", "cycle", "tasks/s"))])
    names = {"grpc-nosync": "gRPC, `false`", "grpc-sync": "gRPC, `true`", "http-nosync": "HTTP, `false`", "http-sync": "HTTP, `true`"}
    disks = {"own": "The runner's own", "0.3ms": "0.3 ms for every write", "1ms": "1 ms for every write"}
    emit("cluster", [(f"{disks[d]}: {names[m]}", ("cluster", f"{d}.{m}", "tasks/s")) for d in disks for m in names], "Disk and load, tasks/s")
    emit("cluster4", [(names[m], ("cluster", f"own.{m}.4shards", "tasks/s")) for m in names], "Four shards, the runner's own disk, tasks/s")
    away = []
    for load_, shards, label in (("http", 1, "HTTP, one shard"), ("http", 3, "HTTP, three shards"), ("grpc", 3, "gRPC, three shards")):
        figure = f"away.{load_}.{shards}"
        for metric, what in (("missed", "entries missed"), ("after_first_s", "caught up after, s"), ("first_s", "first entry after, s"),
                             ("ready_s", "ready after, s"), ("rate_with", "tasks/s with three nodes"), ("rate_without", "tasks/s with two"),
                             ("rate_catching_up", "tasks/s while it catches up")):
            away.append((f"{label}: {what}", ("procs", figure, metric)))
    emit("away", away)
    shards = []
    for nodes, procs, count in ((1, 0, 1), (1, 0, 4), (1, 0, 6), (1, 0, 8), (1, 2, 2), (1, 2, 3), (1, 2, 4), (1, 2, 8),
                                (3, 0, 1), (3, 0, 4), (3, 0, 6), (3, 0, 8), (3, 0, 12), (3, 2, 2), (3, 2, 4), (3, 2, 8)):
        for load_ in ("grpc", "http"):
            label = f"{nodes} node{'s' if nodes > 1 else ''}, {procs or 4} processors, {count} shard{'s' if count > 1 else ''}: {'gRPC' if load_ == 'grpc' else 'HTTP'}"
            shards.append((label, ("procs", f"load.{nodes}.{procs}.{count}", f"{load_} tasks/s")))
    emit("shards", shards, "Nodes, processors, shards and load, tasks/s")
    ids = []
    for name, what in (("in order", "IDs that begin with the time"), ("random", "Random IDs")):
        ids.append((f"{what}: tasks/s", ("ids", "backlog", f"{name} tasks/s")))
        ids.append((f"{what}: blocks read for a task", ("ids", "backlog", f"{name} reads/task")))
        ids.append((f"{what}: a claim, median, ms", ("ids", "backlog", f"{name} claim p50 ms")))
        ids.append((f"{what}: a claim, 99th percentile, ms", ("ids", "backlog", f"{name} claim p99 ms")))
    emit("ids", ids)
    rows = []
    for name, what in (("in-order", "IDs that begin with the time"), ("random", "Random IDs")):
        who = f"{name} claims"
        rows += [(f"{what}: tasks/s", ("ids", "backlog-store", f"{who} tasks/s")),
                 (f"{what}: blocks read for a task", ("ids", "backlog-store", f"{who} blocks read/task")),
                 (f"{what}: blocks from the cache for a task", ("ids", "backlog-store", f"{who} blocks from the cache/task")),
                 (f"{what}: bytes that the store wrote for a task", ("ids", "backlog-store", f"{who} written by the store B/task")),
                 (f"{what}: – into its log", ("ids", "backlog-store", f"{who} written to the log B/task")),
                 (f"{what}: – by flushes", ("ids", "backlog-store", f"{who} flushed B/task")),
                 (f"{what}: – by compactions", ("ids", "backlog-store", f"{who} compacted B/task")),
                 (f"{what}: flushes", ("ids", "backlog-store", f"{who} flushes")),
                 (f"{what}: compactions", ("ids", "backlog-store", f"{who} compactions")),
                 (f"{what}: – that only move a table", ("ids", "backlog-store", f"{who} compactions that only move a table")),
                 (f"{what}: – that only delete", ("ids", "backlog-store", f"{who} compactions that only delete")),
                 (f"{what}: – that only drop tombstones", ("ids", "backlog-store", f"{who} compactions that only drop tombstones")),
                 (f"{what}: tables at the end", ("ids", "backlog-store", f"{who} tables at the end")),
                 (f"{what}: – in level 0", ("ids", "backlog-store", f"{who} tables in level 0 at the end")),
                 (f"{what}: tombstones at the end", ("ids", "backlog-store", f"{who} tombstones at the end")),
                 (f"{what}: the store at the end, MB", ("ids", "backlog-store", f"{who} store MB at the end"))]
    emit("store-claims", rows, "While the backlog is claimed")
    rows = []
    for name, what in (("in-order", "IDs that begin with the time"), ("random", "Random IDs")):
        who = f"{name} plant"
        rows += [(f"{what}: bytes that the store wrote for a task", ("ids", "backlog-store", f"{who} written by the store B/task")),
                 (f"{what}: – into its log", ("ids", "backlog-store", f"{who} written to the log B/task")),
                 (f"{what}: – by flushes", ("ids", "backlog-store", f"{who} flushed B/task")),
                 (f"{what}: – by compactions", ("ids", "backlog-store", f"{who} compacted B/task")),
                 (f"{what}: flushes", ("ids", "backlog-store", f"{who} flushes")),
                 (f"{what}: compactions", ("ids", "backlog-store", f"{who} compactions")),
                 (f"{what}: – that only move a table", ("ids", "backlog-store", f"{who} compactions that only move a table")),
                 (f"{what}: tables at the end", ("ids", "backlog-store", f"{who} tables at the end")),
                 (f"{what}: the store at the end, MB", ("ids", "backlog-store", f"{who} store MB at the end"))]
    emit("store-plant", rows, "While the backlog is planted")
    rows = []
    for nodes, procs, count in ((1, 0, 1), (1, 0, 4), (1, 0, 8), (3, 0, 1), (3, 0, 4), (3, 0, 12)):
        for load_ in ("grpc", "http"):
            label = f"{nodes} node{'s' if nodes > 1 else ''}, {count} shard{'s' if count > 1 else ''}, {'gRPC' if load_ == 'grpc' else 'HTTP'}"
            figure = f"load.{nodes}.{procs}.{count}"
            rows += [(f"{label}: bytes written to the disk for a task", ("procs", figure, f"{load_} written to the disk B/task")),
                     (f"{label}: processor time of the servers for a task, µs", ("procs", figure, f"{load_} server cpu us/task")),
                     (f"{label}: the stores at the end, MB", ("procs", figure, f"{load_} store MB"))]
    emit("procs-disk", rows, "Servers in processes of their own")

    # 2. the full cycle
    for figure in ("cycle-counted", "cycle-batch"):
        rows = [("Tasks/s", ("node", figure, "tasks/s")), ("Processor time per task, µs", ("node", figure, "cpu us/task"))]
        rows += [(f"– {who}, µs", ("node", figure, f"{s} cpu us/task")) for s, who in (("server", "the server"), ("client", "the Go clients"), ("runtime", "collector and scheduler"))]
        rows += [("Allocations per task", ("node", figure, "allocations/task"))]
        rows += [(f"– {who}", ("node", figure, f"{s} allocations/task")) for s, who in (("server", "the server"), ("client", "the Go clients"))]
        rows += [("Allocated per task, kB", ("node", figure, "allocated kB/task"))]
        rows += [(f"– {who}, kB", ("node", figure, f"{s} allocated kB/task")) for s, who in (("server", "the server"), ("client", "the Go clients"))]
        if ("node", figure, "written to the disk B/task") in values:
            rows += [("Written to the disk per task, bytes", ("node", figure, "written to the disk B/task"))]
        emit(figure, rows)
    emit("cycle-keyed", [("With a concurrency key on every task, tasks/s", ("node", "cycle-keyed", "tasks/s"))])

    # 3. the streams
    levels = (1, 4, 16, 32, 64, 128, 256, 512)
    emit("sat-producer", [(f"{c} at once", ("node", "sat-producer", f"c={c}")) for c in levels], "Producer stream, creates/s")
    emit("sat-worker", [(f"{c} slot{'s' if c > 1 else ''}", ("node", "sat-worker", f"c={c}")) for c in levels], "Worker stream, tasks/s")
    emit("stream-rest", [
        ("Creates over REST, creates/s", ("node", "producer-rest", "rate")),
        ("Creates over the stream, creates/s", ("node", "producer-stream", "rate")),
        ("Creates over the stream in batches of 16, creates/s", ("node", "producer-stream-batch", "rate")),
        ("Claims and results over REST, tasks/s", ("node", "worker-rest", "rate")),
        ("Claims and results over the stream, tasks/s", ("node", "worker-stream", "rate")),
    ])

    # 4. the Go benchmarks
    bench = collections.OrderedDict()
    for key in keys("node", "gobench"):
        name, _, unit = key[2].rpartition(" ")
        bench.setdefault(name, {})[unit] = key
    rows = []
    for name, by in bench.items():
        for unit in ("ns/op", "p50-ms", "p99-ms", "create-p99-ms", "B/op", "allocs/op"):
            if unit in by and not (unit == "ns/op" and "p50-ms" in by):
                rows.append((f"`{name.removeprefix('Benchmark')}`, {unit}", by[unit]))
    emit("gobench", rows, "Benchmark")

    # 5. TLS
    rows = []
    for name, what in (("plaintext", "Plaintext"), ("nodes", "TLS between the nodes"), ("streams", "TLS between the nodes and on the streams")):
        rows.append((f"{what}, tasks/s", ("cluster", "tls", f"{name} tasks/s")))
        rows.append((f"{what}, processor time per task, µs", ("cluster", "tls", f"{name} cpu us/task")))
    emit("tls", rows)
    lines = ["| Compared with plaintext | base, tasks/s | head, tasks/s | base, processor time per task | head, processor time per task |", "| --- | ---: | ---: | ---: | ---: |"]
    for name, what in (("nodes", "TLS between the nodes"), ("streams", "TLS between the nodes and on the streams")):
        cells = []
        for metric in (f"{name} tasks/s against plaintext", f"{name} cpu against plaintext"):
            for build in ("base", "head"):
                runs = [v for r in values.get(("cluster", "tls", metric), {}).values() for v in r[build]]
                cells.append(f"{statistics.median(runs):+.1f}% ({min(runs):+.1f}% to {max(runs):+.1f}%)" if runs else "–")
        lines.append(f"| {what} | " + " | ".join(cells) + " |")
    write(directory, "tls-cost", lines)

    # 6. k6
    rows = []
    for figure in sorted({k[1] for k in keys("k6")}):
        for metric, what in (("create med ms", "create, median, ms"), ("create p(99) ms", "create, 99th percentile, ms"),
                             ("claim med ms", "claim, median, ms"), ("claim p(99) ms", "claim, 99th percentile, ms"),
                             ("result med ms", "result, median, ms"), ("result p(99) ms", "result, 99th percentile, ms"),
                             ("iterations rate", "creates/s"), ("server: completed", "tasks completed"),
                             ("server: cpu us/completed task", "processor time of the server per completed task, µs"),
                             ("queue_wait_ms med", "wait in the queue, median, ms")):
            key = ("k6", figure, metric)
            if metric == "iterations rate" and figure != "04-prefill":
                continue  # the other scenarios create at a set rate
            if key in values and any(v for r in values[key].values() for b in r.values() for v in b):
                rows.append((f"{figure}: {what}", key))
    emit("k6", rows, "Scenario")
    lines = ["| Scenario | build | requests that failed, % | checks passed, % | iterations dropped |", "| --- | --- | ---: | ---: | ---: |"]
    for figure in sorted({k[1] for k in keys("k6")}):
        for build in ("base", "head"):
            def worst(metric, pick=max):
                runs = [v for r in values.get(("k6", figure, metric), {}).values() for v in r[build]]
                return pick(runs) if runs else None
            failures = [worst(f"{kind} failed") for kind in ("create", "claim", "result")]
            failures = [f for f in failures if f is not None]
            lines.append(f"| {figure} | {build} | {number(max(failures)) if failures else '–'} | {number(worst('checks passed', min))} | {int(worst('dropped_iterations count') or 0):,} |")
    write(directory, "k6-errors", lines)

    headlines = [
        ("A single node over gRPC, tasks/s", ("node", "cycle", "tasks/s")),
        ("Its processor time for a task, µs", ("node", "cycle-counted", "cpu us/task")),
        ("Its allocations for a task", ("node", "cycle-counted", "allocations/task")),
        ("What it has written to the disk for a task, bytes", ("node", "cycle-counted", "written to the disk B/task")),
        ("The same in batches, tasks/s", ("node", "cycle-batch", "tasks/s")),
        ("Three nodes over gRPC with the syncs, a disk of 0.3 ms, tasks/s", ("cluster", "0.3ms.grpc-sync", "tasks/s")),
        ("Three nodes over HTTP with the syncs, a disk of 0.3 ms, tasks/s", ("cluster", "0.3ms.http-sync", "tasks/s")),
        ("Three nodes in processes, four shards, gRPC, tasks/s", ("procs", "load.3.0.4", "grpc tasks/s")),
        ("A node that was away, HTTP and one shard: caught up after, s", ("procs", "away.http.1", "after_first_s")),
        ("Claims from a backlog, IDs of the server, tasks/s", ("ids", "backlog", "in order tasks/s")),
        ("Claims from a backlog, random IDs, tasks/s", ("ids", "backlog", "random tasks/s")),
        ("Creates over REST, creates/s", ("node", "producer-rest", "rate")),
        ("Creates over the stream, 64 at once, creates/s", ("node", "sat-producer", "c=64")),
        ("k6, 500 tasks a second: a claim at the 99th percentile, ms", ("k6", "01-sustained", "claim p(99) ms")),
    ]
    emit("headlines", [row for row in headlines if row[1] in values], count=False)

    # the runners
    lines = ["| Runner | Processor | Processors | Memory | Kernel | A sync alone: a file that grows | one that has its size |", "| --- | --- | ---: | ---: | --- | ---: | ---: |"]
    for m in sorted(machines, key=lambda m: m["runner"]):
        probe = {(p["disk"], p["file"]): p for p in m["syncprobe"]}
        cell = lambda p: f"{int(p['p50']) / 1000:.2f} ms ({int(p['p25']) / 1000:.2f} to {int(p['p75']) / 1000:.2f})" if p else "–"
        lines.append(f"| {m['runner']} | {m['processor']} | {m['processors']} | {m['memory MB'] / 1000:.0f} GB | {m['kernel']} | {cell(probe.get(('own', 'grows')))} | {cell(probe.get(('own', 'in-place')))} |")
    write(directory, "runners", lines)
    lines = ["| Runner | Disk | Load | Syncs, base | Syncs, head | A sync takes, base | A sync takes, head |", "| --- | --- | --- | ---: | ---: | ---: | ---: |"]
    by = collections.defaultdict(dict)
    for s in syncs:
        by[(s["runner"], ["own", "0.3ms", "1ms"].index(s["disk"]), s["disk"], s["mode"])][s["build"]] = s
    loads = {"grpc-sync": "gRPC", "http-sync": "HTTP"}
    disks = {"own": "its own", "0.3ms": "0.3 ms for every write", "1ms": "1 ms for every write"}
    took = lambda s: f"{int(s['p25']) / 1000:.2f} to {int(s['p75']) / 1000:.2f} ms" if s else "–"
    count = lambda s: f"{int(s['n']):,}" if s else "–"
    for (runner, _, disk, mode), both in sorted(by.items()):
        lines.append(f"| {runner} | {disks[disk]} | {loads[mode]} | {count(both.get('base'))} | {count(both.get('head'))} | {took(both.get('base'))} | {took(both.get('head'))} |")
    write(directory, "syncs", lines)
    lines = ["| Figure | base | head | head / base | on the runners | spread | |", "| --- | ---: | ---: | ---: | ---: | ---: | --- |"]
    titles = {"cycle-counted": "The full cycle: ", "cycle-batch": "The full cycle in batches: ", "cycle-keyed": "The full cycle: ",
              "cluster": "Three nodes: ", "cluster4": "Three nodes, four shards, the runner's own disk: ", "away": "A node that was away, ",
              "ids": "The backlog: ", "store-claims": "The backlog while it is claimed: ", "store-plant": "The backlog while it is planted: ",
              "sat-producer": "Producer stream, ", "sat-worker": "Worker stream, ", "k6": "k6, "}
    for name, f in flagged:
        label = f.label[0].lower() + f.label[1:] if name in titles and not f.label.startswith(("IDs", "HTTP", "TLS", "`")) else f.label
        lines.append(f"| {titles.get(name, '')}{label} | " + " | ".join(f.cells()) + " |")
    write(directory, "flagged", lines)
    lines = ["| Group | Figure | Value | base | head | head / base | on the runners | spread | |", "| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | --- |"]
    for key in sorted(values):
        f = Figure(key, values[key], units[key])
        if not f.ok or not f.sign or f.ratio is None or len(f.rows) < 3:
            continue
        ratios = [r[3] for r in f.rows if r[3] is not None]
        if (all(r > 1 for r in ratios) or all(r < 1 for r in ratios)) and abs(f.ratio - 1) >= 0.02:
            lean = "better" if (f.ratio > 1) == (f.sign > 0) else "worse"
            lines.append(f"| {key[0]} | {key[1]} | {key[2]} | " + " | ".join(f.cells()[:5]) + f" | {lean}{' (marked)' if f.verdict else ''} |")
    write(directory, "leaning", lines)
    write(directory, "failed", [f"- {f['runner']} ({f['run']}): {f['what']}" for f in failed] or ["Nothing failed."])
    # Everything, by runner, for whoever wants to look closer.
    lines = ["| Group | Figure | Value | Runner | Turns | base | head | head / base | spread | |", "| --- | --- | --- | --- | ---: | ---: | ---: | ---: | ---: | --- |"]
    for key in sorted(values):
        f = Figure(key, values[key], units[key])
        if not f.ok:
            continue
        for runner, mb, mh, ratio, s, n in f.rows:
            lines.append(f"| {key[0]} | {key[1]} | {key[2]} | {runner} | {n} | {number(mb)} | {number(mh)} | {'–' if ratio is None else f'{ratio:.0%}'} | {s:.0%} | {f.verdict} |")
    write(directory, "all", lines)
    facts = {"FIGURES": len(shown), "BETTER": sum(1 for _, f in flagged if f.verdict == "better"),
             "WORSE": sum(1 for _, f in flagged if f.verdict == "worse"),
             "OTHER": sum(1 for _, f in flagged if f.verdict in ("more", "less"))}
    with open(os.path.join(directory, "facts.json"), "w", encoding="utf-8") as f:
        json.dump(facts, f)
    print(f"{len(values)} values, {facts['FIGURES']} figures in the tables, {facts['BETTER']} better and {facts['WORSE']} worse beyond the spread, {len(failed)} runs failed")


if __name__ == "__main__":
    main(sys.argv[1:])
