"""Reads the artifacts of the workflow "Performance of two builds" and writes every
value that a run measured as one JSON object per line.

    python3 -I collect.py <directory with the artifacts of a run>... > values.jsonl

An artifact is a directory perf-<part>-<runner>. Nothing in it is run or imported;
its files are read as text.
"""
import json
import os
import re
import sys

FLOAT = r"[-+]?[0-9]*\.?[0-9]+(?:[eE][-+]?[0-9]+)?"


def emit(out, where, figure, metric, build, turn, value, unit):
    out.append({**where, "figure": figure, "metric": metric, "build": build, "round": turn, "value": float(value), "unit": unit})


def cycle(text, add):
    done = re.search(r"completed = (\d+)\s+\((\d+)/s\)", text)
    made = re.search(r"created   = (\d+)\s+\((\d+)/s\)", text)
    if not done:
        return
    add("tasks/s", done.group(2), "tasks/s")
    if made:
        add("created/s", made.group(2), "tasks/s")
    perf = re.search(r"PERF cpu_s=(%s) mallocs=(\d+) bytes=(\d+)(?: written=(\d+) read=(\d+))?" % FLOAT, text)
    tasks = float(done.group(1))
    if perf and tasks:
        add("cpu us/task", float(perf.group(1)) * 1e6 / tasks, "us")
        add("allocations/task", float(perf.group(2)) / tasks, "")
        add("allocated kB/task", float(perf.group(3)) / tasks / 1000, "kB")
        add("tasks in the window", tasks, "")
        add("cpu s in the window", perf.group(1), "s")
        if perf.group(4) is not None:
            add("written to the disk B/task", float(perf.group(4)) / tasks, "B/task")
            add("read from the disk B/task", float(perf.group(5)) / tasks, "B/task")


def saturation(text, add):
    for c, rate, unit in re.findall(r"c=(\d+)\s+(?:created|completed)=\d+\s+rate=\s*(\d+) (creates|tasks)/s", text):
        add("c=%s" % c, rate, unit + "/s")


def throughput(text, add):
    for rate, unit in re.findall(r"(?:REST|STREAM|STREAM-BATCH \(size=\d+\)): (?:created|completed)=.*rate=(\d+) (creates|tasks)/s", text):
        add("rate", rate, unit + "/s")


def gobench(text, add):
    for line in text.splitlines():
        m = re.match(r"(Benchmark\S+?)(?:-\d+)?\s+(\d+)\s+(.*)$", line)
        if not m:
            continue
        fields = m.group(3).split()
        for value, unit in zip(fields[0::2], fields[1::2]):
            if re.fullmatch(FLOAT, value):
                add("%s %s" % (m.group(1), unit), value, unit)


def three(text, add):
    m = re.search(r"create=(\d+)/s\s+complete=(\d+)/s", text)
    if m:
        add("tasks/s", m.group(2), "tasks/s")
        add("created/s", m.group(1), "tasks/s")
    m = re.search(r": (\d+) cycles/s", text)
    if m:
        add("tasks/s", m.group(1), "tasks/s")


TLS = {"plaintext": "plaintext", "TLS between the nodes": "nodes", "TLS between the nodes and on the streams": "streams"}


def tls(text, add):
    pattern = (r"(plaintext|TLS between the nodes and on the streams|TLS between the nodes)\s+(\d+) tasks/s "
               r"\((%s)%%, 95%% confidence (%s)%% to (%s)%%\), (\d+) \S+ of processor time a task "
               r"\((%s)%%, 95%% confidence (%s)%% to (%s)%%\)") % ((FLOAT,) * 6)
    for m in re.finditer(pattern, text):
        name = TLS[m.group(1)]
        add("%s tasks/s" % name, m.group(2), "tasks/s")
        add("%s cpu us/task" % name, m.group(6), "us")
        if name != "plaintext":
            add("%s tasks/s against plaintext" % name, m.group(3), "%")
            add("%s cpu against plaintext" % name, m.group(7), "%")


def processes(text, add):
    for line in text.splitlines():
        if not line.startswith("RESULT "):
            continue
        f = dict(pair.split("=", 1) for pair in line.split()[1:])
        if f["kind"] == "load":
            add("%s tasks/s" % f["load"], f["rate"], "tasks/s")
            add("%s server cpu us/task" % f["load"], f["server_cpu_us"], "us")
            add("%s threads" % f["load"], f["threads"], "")
            if "written_per_task" in f:
                add("%s written to the disk B/task" % f["load"], f["written_per_task"], "B/task")
                add("%s read from the disk B/task" % f["load"], f["read_per_task"], "B/task")
                add("%s syncs/task" % f["load"], f["syncs_per_task"], "syncs/task")
                add("%s store MB" % f["load"], float(f["disk_bytes"]) / 1e6, "MB")
                add("%s compaction debt MB" % f["load"], float(f["debt_bytes"]) / 1e6, "MB")
        else:
            for key, unit in (("missed", "entries"), ("first_s", "s"), ("caught_up_s", "s"), ("after_first_s", "s"), ("ready_s", "s"),
                              ("still_behind", "entries"), ("rate_with", "tasks/s"), ("rate_without", "tasks/s"),
                              ("rate_catching_up", "tasks/s"), ("rate_then", "tasks/s")):
                add(key, f[key], unit)


def backlog(text, add):
    pattern = (r"(in order|random)\s+(\d+) tasks/s \((\d+) to (\d+)\)\s+(%s) reads a task\s+claim p50\s+(\S+) p99\s+(\S+)") % FLOAT
    for m in re.finditer(pattern, text):
        name = m.group(1)
        add("%s tasks/s" % name, m.group(2), "tasks/s")
        add("%s slowest turn" % name, m.group(3), "tasks/s")
        add("%s fastest turn" % name, m.group(4), "tasks/s")
        add("%s reads/task" % name, m.group(5), "")
        add("%s claim p50 ms" % name, duration_ms(m.group(6)), "ms")
        add("%s claim p99 ms" % name, duration_ms(m.group(7)), "ms")


def store(text, add):
    """What Pebble did for the backlog (zz_perf_store_test.go)."""
    for line in text.splitlines():
        if not line.startswith("STORE "):
            continue
        f = dict(pair.split("=", 1) for pair in line.split()[1:])
        who, tasks = "%s %s" % (f["ids"], f["phase"]), float(f["tasks"])
        if f["phase"] == "claims":
            add("%s tasks/s" % who, f["rate"], "tasks/s")
        for key, what in (("flushed_bytes", "flushed"), ("compacted_bytes", "compacted"), ("wal_bytes", "written to the log")):
            add("%s %s B/task" % (who, what), float(f[key]) / tasks, "B/task")
        add("%s written by the store B/task" % who, (float(f["flushed_bytes"]) + float(f["compacted_bytes"]) + float(f["wal_bytes"])) / tasks, "B/task")
        add("%s blocks read/task" % who, float(f["misses"]) / tasks, "reads/task")
        add("%s blocks from the cache/task" % who, float(f["hits"]) / tasks, "")
        for key, what in (("flushes", "flushes"), ("compactions", "compactions"), ("moves", "compactions that only move a table"),
                          ("delete_only", "compactions that only delete"), ("elision_only", "compactions that only drop tombstones"),
                          ("read_triggered", "compactions after reads"), ("files", "tables at the end"), ("level0_files", "tables in level 0 at the end"),
                          ("tombstones", "tombstones at the end")):
            add("%s %s" % (who, what), f[key], "")
        add("%s store MB at the end" % who, float(f["disk_bytes"]) / 1e6, "MB")


def duration_ms(text):
    """A duration as Go prints it, in milliseconds."""
    total = 0.0
    for value, unit in re.findall(r"(%s)(h|ms|µs|us|ns|m|s)" % FLOAT, text):
        total += float(value) * {"h": 3.6e6, "m": 6e4, "s": 1e3, "ms": 1, "µs": 1e-3, "us": 1e-3, "ns": 1e-6}[unit]
    return total


def k6(path, add):
    with open(path, encoding="utf-8") as f:
        data = json.load(f)
    metrics = data.get("metrics", {})
    seconds = data.get("state", {}).get("testRunDurationMs", 0) / 1000
    add("seconds", seconds, "s")
    for kind in ("create", "claim", "result"):
        took = metrics.get("http_req_duration{endpoint:%s}" % kind, {}).get("values", {})
        for stat in ("med", "p(95)", "p(99)"):
            if stat in took:
                add("%s %s ms" % (kind, stat), took[stat], "ms")
        count = metrics.get("http_reqs{endpoint:%s}" % kind, {}).get("values", {})
        if "count" in count:
            add("%s requests" % kind, count["count"], "")
            if seconds:
                add("%s requests/s" % kind, count["count"] / seconds, "1/s")
        failed = metrics.get("http_req_failed{endpoint:%s}" % kind, {}).get("values", {})
        if "rate" in failed:
            add("%s failed" % kind, failed["rate"] * 100, "%")
    for name, key, unit in (("dropped_iterations", "count", ""), ("iterations", "rate", "1/s"), ("queue_wait_ms", "med", "ms"), ("queue_wait_ms", "p(99)", "ms")):
        values = metrics.get(name, {}).get("values", {})
        if key in values:
            add("%s %s" % (name, key), values[key], unit)
    checks = metrics.get("checks", {}).get("values", {})
    if "rate" in checks:
        add("checks passed", checks["rate"] * 100, "%")


def served(path, add):
    """What the server counted, and the processor time of its process, at the end of a scenario."""
    if not os.path.exists(path):
        return
    totals = {}
    with open(path, encoding="utf-8") as f:
        for line in f:
            name = re.split(r"[{ ]", line, maxsplit=1)[0]
            totals[name] = totals.get(name, 0.0) + float(line.split()[-1])
    done, cpu = totals.get("codeq_task_completed_total", 0), totals.get("process_cpu_seconds_total", 0)
    add("server: created", totals.get("codeq_task_created_total", 0), "")
    add("server: completed", done, "")
    add("server: cpu s", cpu, "s")
    if done:
        add("server: cpu us/completed task", cpu * 1e6 / done, "us")


NODE = {"cycle": cycle, "cycle-keyed": cycle, "cycle-counted": cycle, "cycle-batch": cycle, "sat-producer": saturation,
        "sat-worker": saturation, "producer-rest": throughput, "producer-stream": throughput,
        "producer-stream-batch": throughput, "worker-rest": throughput, "worker-stream": throughput, "gobench": gobench}


def parser(group, figure):
    if group == "node":
        return NODE.get(figure)
    if group == "cluster":
        if figure == "tls":
            return tls
        if figure.startswith(("syncs.", "profile.")):
            return None
        return three
    if group == "procs":
        return processes
    if group == "ids":
        return {"backlog": backlog, "backlog-store": store}.get(figure)
    return None


def machine(path):
    """What machine.txt says of the runner."""
    with open(path, encoding="utf-8", errors="replace") as f:
        text = f.read()
    facts = {}
    m = re.search(r"Model name:\s+(.*)", text)
    facts["processor"] = m.group(1).strip() if m else "?"
    m = re.search(r"nproc (\d+)", text)
    facts["processors"] = int(m.group(1)) if m else 0
    m = re.search(r"^Mem:\s+(\d+)", text, re.M)
    facts["memory MB"] = int(m.group(1)) if m else 0
    m = re.search(r"^image (.*)$", text, re.M)
    facts["image"] = m.group(1).strip() if m else "?"
    m = re.search(r"^(Linux \S+)", text, re.M)
    facts["kernel"] = m.group(1) if m else "?"
    facts["date"] = text.splitlines()[0] if text else "?"
    for name, sha in re.findall(r"^(base|head) \S+ ([0-9a-f]{40})$", text, re.M):
        facts[name] = sha
    facts["syncprobe"] = [dict(pair.split("=", 1) for pair in line.split()[1:-1])
                          for line in text.splitlines() if line.startswith("SYNCPROBE ")]
    return facts


def main(roots):
    out, machines, failed, syncs = [], [], [], []
    for nth, root in enumerate(roots):
        run = os.path.basename(os.path.normpath(root))
        again = "" if nth == 0 else str(nth + 1)  # the runners of a later run are other machines
        for artifact in sorted(os.listdir(root)):
            m = re.fullmatch(r"perf-([a-z0-9]+)-([a-z])", artifact)
            base = os.path.join(root, artifact)
            if not m or not os.path.isdir(base):
                continue
            where = {"run": run, "part": m.group(1), "runner": "%s-%s%s" % (m.group(1), m.group(2), again)}
            if os.path.exists(os.path.join(base, "machine.txt")):
                machines.append({**where, **machine(os.path.join(base, "machine.txt"))})
            if os.path.exists(os.path.join(base, "failed.txt")):
                with open(os.path.join(base, "failed.txt"), encoding="utf-8") as f:
                    failed += [{**where, "what": line.strip()} for line in f if line.strip()]
            if os.path.exists(os.path.join(base, "syncs.txt")):
                with open(os.path.join(base, "syncs.txt"), encoding="utf-8") as f:
                    for line in f:
                        if line.startswith("SYNCS "):
                            syncs.append({**where, **dict(pair.split("=", 1) for pair in line.split()[1:-1])})
            logs = os.path.join(base, "logs")
            if not os.path.isdir(logs):
                continue
            for group in sorted(os.listdir(logs)):
                for figure in sorted(os.listdir(os.path.join(logs, group))):
                    directory = os.path.join(logs, group, figure)
                    for name in sorted(os.listdir(directory)):
                        m = re.fullmatch(r"(base|head)-r(\d+)\.(log|json)", name)
                        if not m or m.group(2) == "0":
                            continue  # round 0 has the profiles and the times of the syncs
                        build, turn, kind = m.group(1), int(m.group(2)), m.group(3)

                        def add(metric, value, unit, figure=figure, build=build, turn=turn):
                            emit(out, {**where, "group": group}, figure, metric, build, turn, value, unit)

                        path = os.path.join(directory, name)
                        if group == "k6":
                            if kind == "json":
                                k6(path, add)
                                served(path[:-len("json")] + "metrics", add)
                            continue
                        parse = parser(group, figure)
                        if parse and kind == "log":
                            with open(path, encoding="utf-8", errors="replace") as f:
                                parse(f.read(), add)
    for value in out:
        print(json.dumps({"kind": "value", **value}))
    for value in machines:
        print(json.dumps({"kind": "machine", **value}))
    for value in failed:
        print(json.dumps({"kind": "failed", **value}))
    for value in syncs:
        print(json.dumps({"kind": "syncs", **value}))


if __name__ == "__main__":
    main(sys.argv[1:])
