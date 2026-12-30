"""Splits the processor time and the allocations of a full cycle between the server
and the Go clients, which TestProfile_FullCycle runs in one process.

    python3 -I split.py <directory with the artifacts of a run>... > split.jsonl

For every turn of cycle-counted and cycle-batch it reads the CPU profile and the
allocation profile of the turn with "go tool pprof -raw", and sorts every sample by
its stack, from the start of the goroutine on. The first frame that belongs to one
side decides:

  client   pkg/workerclient, pkg/producerclient, pkg/internal/remote, the load of
           the benchmark (internal/bench), and the client half of gRPC
  server   every other package of codeq, Pebble, Raft, gin, net/http's server, and
           the server half of gRPC
  runtime  a stack with neither: the collector in the background, the scheduler

The shares are applied to what the process used in the window (the line PERF of
the turn), so the three add up to the whole.
"""
import collections
import json
import os
import re
import subprocess
import sys

CLIENT = (
    "/codeq/pkg/workerclient", "/codeq/pkg/producerclient", "/codeq/pkg/internal/remote", "/codeq/internal/bench.",
    "grpc/internal/transport.(*http2Client)", "grpc/internal/transport.newHTTP2Client", "grpc/internal/transport.NewHTTP2Client",
    "google.golang.org/grpc.(*ClientConn)", "google.golang.org/grpc.(*addrConn)", "google.golang.org/grpc.(*clientStream)",
    "google.golang.org/grpc.(*csAttempt)", "google.golang.org/grpc.newClientStream", "google.golang.org/grpc.(*ccBalancerWrapper)",
    "google.golang.org/grpc.(*acBalancerWrapper)", "google.golang.org/grpc.(*ccResolverWrapper)", "google.golang.org/grpc.Dial",
    "google.golang.org/grpc.NewClient",
)
SERVER = (
    "/codeq/internal/", "/codeq/pkg/", "/codeq/cmd/",
    "grpc/internal/transport.(*http2Server)", "grpc/internal/transport.NewServerTransport", "google.golang.org/grpc.(*Server)",
    "github.com/cockroachdb/pebble", "github.com/hashicorp/raft", "github.com/gin-gonic/gin", "net/http.(*conn)", "net/http.(*Server)",
)


def side(frames):
    """frames are the functions of a stack, the start of the goroutine first."""
    for name in frames:
        if any(p in name for p in CLIENT):
            return "client"
        if any(p in name for p in SERVER):
            return "server"
    return "runtime"


def raw(path):
    """Returns the sample types of a profile and its samples as (values, frames from the root on)."""
    text = subprocess.run(["go", "tool", "pprof", "-raw", os.path.abspath(path)], check=True, capture_output=True, text=True,
                          cwd=os.path.dirname(os.path.abspath(__file__))).stdout
    lines = text.splitlines()
    at = lines.index("Samples:")
    types = [name.removesuffix("[dflt]") for name in lines[at + 1].split()]
    samples, locations, section, current = [], {}, "samples", None
    for line in lines[at + 2:]:
        if line.startswith("Locations"):
            section = "locations"
            continue
        if line.startswith("Mappings"):
            break
        if section == "samples":
            m = re.match(r"\s*((?:-?\d+\s+)*-?\d+):\s*([\d\s]*)$", line)
            if m:
                samples.append(([int(v) for v in m.group(1).split()], [int(v) for v in m.group(2).split()]))
            continue
        m = re.match(r"\s*(\d+): 0x[0-9a-f]+ (?:M=\d+ )?(.*)$", line)
        if m:
            current = int(m.group(1))
            locations[current] = [m.group(2)]
        elif current is not None and line.strip():
            locations[current].append(line.strip())
    out = []
    for values, ids in samples:
        frames = []
        for loc in reversed(ids):  # the leaf comes first in a sample
            frames.extend(reversed(locations.get(loc, [])))  # and the innermost of inlined functions
        out.append((values, frames))
    return types, out


def shares(path, wanted):
    types, samples = raw(path)
    totals = {w: collections.Counter() for w in wanted}
    for values, frames in samples:
        s = side(frames)
        for w in wanted:
            totals[w][s] += values[types.index(w)]
    return totals


def main(roots):
    for root in roots:
        run = os.path.basename(os.path.normpath(root))
        for artifact in sorted(os.listdir(root)):
            m = re.fullmatch(r"perf-node-([a-z])", artifact)
            if not m:
                continue
            where = {"kind": "value", "run": run, "part": "node", "runner": "node-" + m.group(1), "group": "node"}
            for figure in ("cycle-counted", "cycle-batch"):
                directory = os.path.join(root, artifact, "profiles", "node", figure)
                if not os.path.isdir(directory):
                    continue
                for turn in sorted(os.listdir(directory)):
                    m2 = re.fullmatch(r"(base|head)-r(\d+)", turn)
                    log = os.path.join(root, artifact, "logs", "node", figure, turn + ".log")
                    if not m2 or not os.path.exists(log):
                        continue
                    with open(log, encoding="utf-8", errors="replace") as f:
                        text = f.read()
                    done = re.search(r"completed = (\d+)\s+\((\d+)/s\)", text)
                    perf = re.search(r"PERF cpu_s=([0-9.]+) mallocs=(\d+) bytes=(\d+)", text)
                    if not done or not perf:
                        continue
                    tasks = float(done.group(1))
                    cpu = shares(os.path.join(directory, turn, "cpu.pb.gz"), ["cpu/nanoseconds"])["cpu/nanoseconds"]
                    alloc = shares(os.path.join(directory, turn, "alloc.pb.gz"), ["alloc_objects/count", "alloc_space/bytes"])
                    rows = []
                    whole = sum(cpu.values())
                    rows.append(("cpu in the profile, of the processor time", 100 * whole / 1e9 / float(perf.group(1)), "%"))
                    for s in ("server", "client", "runtime"):
                        rows.append(("%s cpu us/task" % s, cpu[s] / whole * float(perf.group(1)) * 1e6 / tasks, "us"))
                        rows.append(("%s cpu share" % s, 100 * cpu[s] / whole, "%"))
                    objects, space = alloc["alloc_objects/count"], alloc["alloc_space/bytes"]
                    for s in ("server", "client", "runtime"):
                        rows.append(("%s allocations/task" % s, objects[s] / sum(objects.values()) * float(perf.group(2)) / tasks, ""))
                        rows.append(("%s allocated kB/task" % s, space[s] / sum(space.values()) * float(perf.group(3)) / tasks / 1000, "kB"))
                    for metric, value, unit in rows:
                        print(json.dumps({**where, "figure": figure, "metric": metric, "build": m2.group(1), "round": int(m2.group(2)), "value": value, "unit": unit}))


if __name__ == "__main__":
    main(sys.argv[1:])
