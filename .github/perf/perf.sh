#!/usr/bin/env bash
# The measurements of the branch trial/perf-full, on one runner. Two builds, base
# and head of .github/perf/refs, take turns. Everything that a run prints is kept
# under $RUNNER_TEMP/out, which the workflow uploads; nothing is worked out here.
#
#   perf.sh machine                the processor, the disk, and how long a sync takes
#   perf.sh build <what>...        bench, server, pebble (test binaries) or codeq-server
#   perf.sh node | cluster | procs | ids | k6
#   perf.sh tls                    the cost of TLS alone, which cluster has as well
#
# PERF_SMOKE=true runs a little of each part, to try the rig.
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
T="$RUNNER_TEMP"
OUT="$T/out"
STORE="$T/store"
SMOKE="${PERF_SMOKE:-false}"
BUILDS=(base head)
mkdir -p "$OUT" "$STORE"

ref() { sed -n "s/^$1=//p" "$HERE/refs"; }

# A commit of a pull request is on no branch that the checkout has fetched.
have() {
  local name
  for name in "${BUILDS[@]}"; do
    git cat-file -e "$(ref "$name")^{commit}" 2> /dev/null || git fetch --quiet origin "$(ref "$name")"
  done
}

# The build that goes first changes with every round, so that a drift of the
# machine meets both.
order() { if (($1 % 2)); then echo "base head"; else echo "head base"; fi; }

rounds() { if [ "$SMOKE" = true ]; then echo 1; else echo "$1"; fi; }

calm() {
  sync
  sleep 1
}

# Connections that were closed keep their ports for a minute. A test that opens
# one for most of its requests waits until the ones of the test before are free.
ports() {
  local n
  n="$(ss -Htan state time-wait | wc -l)"
  if [ "$n" -gt 15000 ]; then echo "   $n ports are still held"; fi
  while [ "$(ss -Htan state time-wait | wc -l)" -gt 15000 ]; do sleep 5; done
}

package() {
  case "$1" in
    bench) echo internal/bench ;;
    server) echo internal/bootstrap/server ;;
    pebble) echo internal/storage/adapter/pebble ;;
  esac
}

# What the next run differs in. Every run puts them back.
usual() {
  WRAP=()                 # a command that runs the test, a memory limit for example
  FLAGS=()                # more flags for the test binary
  TIMEOUT=15m
  DISK="$STORE"           # where the stores of the test are
  SHOW='^(ok|PASS|FAIL)'  # what the log of the job shows of the output
}
usual

# run <group> <figure> <build> <round> <binary> <pattern> [<name>=<value>...]
run() {
  local group="$1" figure="$2" build="$3" round="$4" bin="$5" pattern="$6"
  shift 6
  local dir="$OUT/logs/$group/$figure" log
  mkdir -p "$dir"
  log="$dir/$build-r$round.log"
  calm
  case "$figure" in
    producer-rest | worker-rest | worker-stream | sat-worker | gobench) ports ;;
  esac
  if ! (cd "$T/src/$build/$(package "$bin")" && "${WRAP[@]}" env TMPDIR="$DISK" "$@" "$T/bin/$build-$bin.test" \
    -test.run="$pattern" -test.count=1 -test.timeout="$TIMEOUT" -test.v "${FLAGS[@]}") > "$log" 2>&1; then
    echo "FAILED $group/$figure $build r$round"
    grep -E -- "--- FAIL|panic|_test\.go:[0-9]+:|signal|Killed" "$log" | head -20 || true
    echo "$group/$figure $build r$round" >> "$OUT/failed.txt"
  fi
  echo "-- $(date -u +%T) $group/$figure $build r$round: $(grep -hoE "$SHOW" "$log" | tr '\n' ' ' | cut -c1-400)"
  usual
}

# turns <rounds> <command>...: the command with the round and the build at its end.
turns() {
  local n="$1" round build
  shift
  for round in $(seq 1 "$n"); do
    for build in $(order "$round"); do "$@" "$round" "$build"; done
  done
}

machine() {
  have
  {
    date -u
    echo "image ${ImageOS:-} ${ImageVersion:-}"
    uname -srm
    lscpu | grep -E "Model name|Thread|Core|Socket|MHz|L3" || true
    echo "nproc $(nproc)"
    free -m
    sudo mount -o remount,barrier=1 /
    grep -E " / " /proc/mounts
    df -h / "$T"
    lsblk -d -o NAME,SIZE,ROTA,MODEL 2> /dev/null || true
    go version
    echo "base $(ref base) $(git rev-parse "$(ref base)^{commit}")"
    echo "head $(ref head) $(git rev-parse "$(ref head)^{commit}")"
    go run "$HERE/syncprobe.go" own "$STORE"
  } 2>&1 | tee "$OUT/machine.txt"
}

build() {
  have
  mkdir -p "$T/bin" "$T/src"
  local name what
  for name in "${BUILDS[@]}"; do
    if [ ! -d "$T/src/$name" ]; then
      git worktree add --quiet --detach "$T/src/$name" "$(ref "$name")"
      cp "$HERE/zz_perf_test.go" "$T/src/$name/internal/bench/"
      cp "$HERE/zz_perf_processes_test.go" "$T/src/$name/internal/bootstrap/server/"
      cp "$HERE/zz_perf_store_test.go" "$T/src/$name/internal/storage/adapter/pebble/"
    fi
    (
      cd "$T/src/$name"
      echo "$name: $(git log -1 --format='%H %cd %s' --date=short)"
      for what in "$@"; do
        if [ "$what" = codeq-server ]; then
          go build -o "$T/bin/$name-codeq-server" ./cmd/server
        else
          go test -c -tags=bench -o "$T/bin/$name-$what.test" "./$(package "$what")"
        fi
      done
    )
  done
  {
    go version "$T"/bin/*
    sha256sum "$T"/bin/*
  } | tee "$OUT/builds.txt"
}

# keep <directory> <group> <figure> <build> <round>: the profiles of a run.
keep() {
  mkdir -p "$OUT/profiles/$2/$3"
  rm -rf "$OUT/profiles/$2/$3/$4-r$5"
  if [ -d "$1" ]; then mv "$1" "$OUT/profiles/$2/$3/$4-r$5"; fi
}

# --- a single node -------------------------------------------------------------

cycle() { # <round> <build>
  SHOW='(created|completed) += [0-9]+ +\([0-9]+/s\)'
  run node cycle "$2" "$1" bench '^TestProfile_FullCycle$'
  rm -rf /tmp/codeq-profiles/keyed
  keep /tmp/codeq-profiles node cycle "$2" "$1"
}

cycle_keyed() { # <round> <build>
  SHOW='(created|completed) += [0-9]+ +\([0-9]+/s\)'
  run node cycle-keyed "$2" "$1" bench '^TestProfile_FullCycleKeyed$'
  keep /tmp/codeq-profiles/keyed node cycle-keyed "$2" "$1"
}

cycle_counted() { # <figure> <round> <build> [<name>=<value>...]
  local figure="$1" round="$2" build="$3"
  shift 3
  rm -rf "$OUT/profiles/node/$figure/$build-r$round"
  SHOW='completed += [0-9]+ +\([0-9]+/s\)|PERF .*'
  run node "$figure" "$build" "$round" bench '^TestPerfFullCycle$' PERF_PROFILES="$OUT/profiles/node/$figure/$build-r$round" "$@"
}

cycle_single() { cycle_counted cycle-counted "$1" "$2"; }
cycle_batch() { cycle_counted cycle-batch "$1" "$2" PHASE8_SHARDS=4 PHASE6_BATCH=32 PHASE6_PROD_BATCH=8; }

# In this order a test that needs many ports follows one that needs few.
STREAMS=(
  "producer-rest ^TestProducerThroughput_RESTPath$"
  "sat-producer ^TestSaturation_ProducerStreamPath$"
  "worker-rest ^TestThroughput_RESTPath$"
  "producer-stream ^TestProducerThroughput_StreamPath$"
  "producer-stream-batch ^TestProducerThroughput_StreamBatchPath$"
  "worker-stream ^TestThroughput_StreamPath$"
  "sat-worker ^TestSaturation_StreamPath$"
)

streams() { # <round> <build>
  local entry
  for entry in "${STREAMS[@]}"; do
    SHOW='rate= *[0-9]+'
    run node "${entry%% *}" "$2" "$1" bench "${entry#* }"
  done
}

# As the workflow benchmark-regression.yml runs them, but without the tests of
# the package, which the other turns run.
gobench() { # <round> <build>
  FLAGS=(-test.bench=. -test.benchmem -test.benchtime=3s)
  TIMEOUT=10m
  SHOW='^Benchmark[^ ]+-[0-9]+'
  run node gobench "$2" "$1" bench '^$'
}

# One more turn with a CPU profile of each, which is no figure.
node_profiles() {
  local build entry dir
  for build in "${BUILDS[@]}"; do
    for entry in "${STREAMS[@]}"; do
      dir="$OUT/profiles/node/${entry%% *}"
      mkdir -p "$dir"
      FLAGS=(-test.cpuprofile="$dir/$build.cpu.pb.gz")
      SHOW='rate= *[0-9]+'
      run node "${entry%% *}" "$build" 0 bench "${entry#* }"
    done
    dir="$OUT/profiles/node/gobench"
    mkdir -p "$dir"
    FLAGS=(-test.bench=. -test.benchmem -test.benchtime=3s -test.cpuprofile="$dir/$build.cpu.pb.gz" -test.memprofile="$dir/$build.mem.pb.gz")
    TIMEOUT=10m
    run node gobench "$build" 0 bench '^$'
  done
}

node() {
  turns "$(rounds 7)" cycle
  turns "$(rounds 5)" cycle_single
  turns "$(rounds 5)" cycle_batch
  turns "$(rounds 3)" cycle_keyed
  turns "$(rounds 5)" streams
  turns "$(rounds 5)" gobench
  if [ "$SMOKE" != true ]; then node_profiles; fi
}

# --- three nodes in one process ------------------------------------------------

# slow <nanoseconds> <directory>...: a disk in memory for each directory, which
# takes so long for every read and write.
slow() {
  local nsec="$1" n=0 dir
  shift
  for dir in /mnt/slow*; do
    if mountpoint -q "$dir"; then sudo umount "$dir"; fi
  done
  sudo modprobe -r null_blk 2> /dev/null || true
  sudo modprobe null_blk nr_devices=$# gb=$((30 / $#)) bs=4096 memory_backed=1 discard=1 \
    irqmode=2 completion_nsec="$nsec" hw_queue_depth=128
  for dir in "$@"; do
    sudo mkfs.ext4 -q -E lazy_itable_init=0,lazy_journal_init=0 "/dev/nullb$n"
    sudo mkdir -p "$dir"
    sudo mount -o discard "/dev/nullb$n" "$dir"
    sudo chown "$USER" "$dir"
    n=$((n + 1))
  done
  grep " /mnt/slow" /proc/mounts
  echo "every write takes $(cat /sys/module/null_blk/parameters/completion_nsec) ns"
  go run "$HERE/syncprobe.go" "${nsec}ns" "$1" | tee -a "$OUT/machine.txt"
}

pattern() { # <mode> <shards>
  case "$1" in
    grpc-sync) echo "^TestRaftBench_GRPC\$/^fsyncOnCommit=true\$/^shards=$2\$" ;;
    grpc-nosync) echo "^TestRaftBench_GRPC\$/^fsyncOnCommit=false\$/^shards=$2\$" ;;
    http-sync) echo "^TestRaftBench_SmartRouting\$/^fsyncOnCommit=true\$/^shards=$2\$" ;;
    http-nosync) echo "^TestRaftBench_SmartRouting\$/^fsyncOnCommit=false\$/^shards=$2\$" ;;
  esac
}

MODES=(grpc-nosync grpc-sync http-nosync http-sync)
RATES='complete=[0-9]+/s|[0-9]+ cycles/s'

three() { # <disk> <directory> <round> <build>
  local mode
  for mode in "${MODES[@]}"; do
    DISK="$2"
    SHOW="$RATES"
    run cluster "$1.$mode" "$4" "$3" server "$(pattern "$mode" 1)"
  done
}

# With four shards the three nodes have twelve stores, and docs/performance.md
# says to give the process 16 threads.
three_four() { # <round> <build>
  local mode
  for mode in "${MODES[@]}"; do
    SHOW="$RATES"
    run cluster "own.$mode.4shards" "$2" "$1" server "$(pattern "$mode" 4)" GOMAXPROCS=16
  done
}

# syncs <disk> <directory>: how long the syncs take under the two loads that
# sync, for each build. These runs are no figures.
syncs() {
  local build mode pid
  mkdir -p "$OUT/syncs"
  for build in "${BUILDS[@]}"; do
    for mode in grpc-sync http-sync; do
      sudo rm -f "$T/syncs.txt" "$T/bpftrace.pid"
      # shellcheck disable=SC2016
      sudo sh -c 'echo $$ > "$1"; exec bpftrace -q -o "$2" -e "$3"' sh "$T/bpftrace.pid" "$T/syncs.txt" '
        BEGIN { printf("ready\n"); }
        tracepoint:syscalls:sys_enter_fdatasync { @t[tid] = nsecs; }
        tracepoint:syscalls:sys_exit_fdatasync /@t[tid]/ { printf("%d\n", (nsecs - @t[tid]) / 1000); delete(@t[tid]); }
        END { clear(@t); }' &
      for _ in $(seq 1 60); do
        if sudo grep -q ready "$T/syncs.txt" 2> /dev/null; then break; fi
        sleep 1
      done
      DISK="$2"
      SHOW="$RATES"
      run cluster "syncs.$1.$mode" "$build" 0 server "$(pattern "$mode" 1)"
      pid="$(sudo cat "$T/bpftrace.pid")"
      sudo kill -INT "$pid"
      wait || true
      sudo grep -E '^[0-9]+$' "$T/syncs.txt" > "$OUT/syncs/$1.$mode.$build.txt" || true
      sort -n "$OUT/syncs/$1.$mode.$build.txt" | awk -v d="$1" -v m="$mode" -v b="$build" '
        { v[NR] = $1 }
        END { if (NR) printf("SYNCS disk=%s mode=%s build=%s n=%d p10=%d p25=%d p50=%d p75=%d p90=%d us\n", d, m, b, NR,
                v[int(NR*.1)+1], v[int(NR*.25)+1], v[int(NR*.5)+1], v[int(NR*.75)+1], v[int(NR*.9)+1]) }' | tee -a "$OUT/syncs.txt"
    done
  done
}

tls() { # <round> <build>
  SHOW='[0-9]+ tasks/s \([^)]*\), [0-9]+ [^ ]+ of processor time a task \([^)]*\)'
  run cluster tls "$2" "$1" server '^TestRaftBench_GRPCWithTLS$'
}

# The cost of TLS by itself, when a commit message asks for it with [only tls]:
# three more runs of each build, and one of each with a CPU profile.
tls_only() {
  local build
  turns "$(rounds 3)" tls
  for build in "${BUILDS[@]}"; do
    mkdir -p "$OUT/profiles/cluster/tls"
    FLAGS=(-test.cpuprofile="$OUT/profiles/cluster/tls/$build.cpu.pb.gz")
    tls 0 "$build"
  done
}

cluster_profiles() {
  local build mode dir
  for build in "${BUILDS[@]}"; do
    for mode in "${MODES[@]}"; do
      dir="$OUT/profiles/cluster/own.$mode"
      mkdir -p "$dir"
      FLAGS=(-test.cpuprofile="$dir/$build.cpu.pb.gz")
      SHOW="$RATES"
      run cluster "profile.own.$mode" "$build" 0 server "$(pattern "$mode" 1)"
    done
  done
}

cluster() {
  turns "$(rounds 7)" three own "$STORE"
  turns "$(rounds 5)" three_four
  if [ "$SMOKE" != true ]; then cluster_profiles; fi
  sudo apt-get update -qq
  sudo apt-get install -y -qq bpftrace > /dev/null
  syncs own "$STORE"
  slow 300000 /mnt/slow
  turns "$(rounds 5)" three 0.3ms /mnt/slow
  syncs 0.3ms /mnt/slow
  slow 1000000 /mnt/slow
  turns "$(rounds 5)" three 1ms /mnt/slow
  syncs 1ms /mnt/slow
  sudo umount /mnt/slow
  if [ "$SMOKE" != true ]; then turns 3 tls; fi
}

# --- servers in processes of their own -----------------------------------------

WINDOW=8s
AWAY=30s

process() { # <case> <round> <build>
  SHOW='^RESULT.*'
  run procs "${1//\//.}" "$3" "$2" server '^TestPerfProcesses$' \
    PERF_PLAN="$1" PERF_SERVER="$T/bin/$3-codeq-server" PERF_DISKS=/mnt/slow0:/mnt/slow1:/mnt/slow2 \
    PERF_WINDOW="$WINDOW" PERF_AWAY="$AWAY"
}

procs() {
  local entry
  local away=(away/http/1 away/http/3 away/grpc/3)
  # nodes/processors/shards, the rows of "Several shards", and one shard beside them.
  local loads=(1/0/1 1/0/4 1/0/6 1/0/8 1/2/2 1/2/3 1/2/4 1/2/8 3/0/1 3/0/4 3/0/6 3/0/8 3/0/12 3/2/2 3/2/4 3/2/8)
  if [ "$SMOKE" = true ]; then
    away=(away/http/1 away/grpc/3)
    loads=(1/2/2 3/0/4)
    WINDOW=3s
    AWAY=5s
  fi
  slow 300000 /mnt/slow0 /mnt/slow1 /mnt/slow2
  for entry in "${away[@]}"; do turns "$(rounds 3)" process "$entry"; done
  for entry in "${loads[@]}"; do turns "$(rounds 3)" process "load/$entry"; done
}

# --- the IDs ---------------------------------------------------------------------

# jobs_of <log>: what the store says of every flush and compaction goes into a
# file of its own, which is long.
jobs_of() {
  grep -E '\[JOB [0-9]+\]' "$1" | gzip > "${1%.log}.jobs.gz" || true
  sed -i -E '/\[JOB [0-9]+\]/d' "$1"
}

backlog() { # <figure> <round> <build>
  TIMEOUT=20m
  SHOW='(in order|random) +[0-9]+ tasks/s \([^)]*\) +[0-9.]+ reads a task'
  run ids "$1" "$3" "$2" pebble '^TestBacklogBench$'
  jobs_of "$OUT/logs/ids/$1/$3-r$2.log"
}

# The same backlog with what Pebble did for it (zz_perf_store_test.go).
store() { # <round> <build> [<name>=<value>...]
  local round="$1" build="$2"
  shift 2
  TIMEOUT=20m
  SHOW='^STORE ids=[a-z-]+ phase=[a-z]+ tasks=[0-9]+ rate=[0-9]+ flushes=[0-9]+ compactions=[0-9]+'
  run ids backlog-store "$build" "$round" pebble '^TestPerfBacklogStore$' "$@"
  jobs_of "$OUT/logs/ids/backlog-store/$build-r$round.log"
}

# docs/performance.md took its table with 600 MB for a process that only claims,
# from stores that another process had filled. This benchmark fills its stores
# itself, and under a memory limit the kernel ends it while it does: with 600 MB
# and with 1 GB, in both builds (WRAP=(sudo systemd-run --quiet --scope -p
# MemoryMax=1G -p MemorySwapMax=0 "--uid=$(id -u)") before a run). So it has none.
ids() {
  if [ "$SMOKE" = true ]; then
    # The benchmark has two million tasks whatever one asks for: no short turn of it.
    store 1 base PERF_BACKLOG=100000 PERF_TURNS=2
    store 1 head PERF_BACKLOG=100000 PERF_TURNS=2
    return
  fi
  turns 3 backlog backlog
  turns 2 store
  # One more turn of each build with a CPU profile, which is no figure.
  local build
  for build in "${BUILDS[@]}"; do
    mkdir -p "$OUT/profiles/ids/backlog-store"
    FLAGS=(-test.cpuprofile="$OUT/profiles/ids/backlog-store/$build.cpu.pb.gz")
    store 0 "$build"
  done
}

# --- k6 --------------------------------------------------------------------------

K6_VERSION=v0.55.0 # the one of deploy/docker-compose/local-dev/compose.yaml

# scenario <figure> <script> [<name>=<value>...] <round> <build>: a new server of
# the build, with an empty store, and one scenario against it.
scenario() {
  local figure="$1" script="$2" pid pair
  shift 2
  local all=("$@") args=()
  local build="${all[-1]}" round="${all[-2]}"
  for pair in "${all[@]:0:${#all[@]}-2}"; do args+=(-e "$pair"); done
  local dir="$OUT/logs/k6/$figure"
  mkdir -p "$dir"
  calm
  ports
  rm -rf "$STORE/k6"
  mkdir -p "$STORE/k6"
  env -i PATH="$PATH" HOME="$HOME" TMPDIR="$STORE/k6" PORT=8080 CODEQ_ENV=dev LOG_LEVEL=error \
    PERSISTENCE_PROVIDER=pebble "PERSISTENCE_CONFIG={\"path\":\"$STORE/k6/data\"}" \
    STORAGE_ADMISSION_MAX_USED_FRACTION=1 STORAGE_RESERVE_BYTES=0 \
    PRODUCER_AUTH_PROVIDER=static 'PRODUCER_AUTH_CONFIG={"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}' \
    WORKER_AUTH_PROVIDER=static 'WORKER_AUTH_CONFIG={"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}' \
    WORKER_STREAM_ADDR=127.0.0.1:9091 PRODUCER_STREAM_ADDR=127.0.0.1:9092 \
    "$T/bin/$build-codeq-server" > "$dir/$build-r$round.server.log" 2>&1 &
  pid=$!
  for _ in $(seq 1 150); do
    if curl -fs -o /dev/null http://127.0.0.1:8080/readyz; then break; fi
    sleep 0.2
  done
  "$T/k6" run --quiet --no-usage-report --summary-trend-stats="avg,min,med,p(90),p(95),p(99),max" \
    --summary-export="$dir/$build-r$round.export.json" -e PERF_SUMMARY="$dir/$build-r$round.json" "${args[@]}" \
    "$T/k6-scripts/zz_$script" > "$dir/$build-r$round.log" 2>&1 ||
    echo "k6 ended with $? for $figure $build r$round"
  curl -fs http://127.0.0.1:8080/metrics | grep -E "^(codeq_task_(created|claimed|completed)_total|process_cpu_seconds_total)" > "$dir/$build-r$round.metrics" || true
  kill "$pid"
  wait "$pid" || true
  echo "-- $(date -u +%T) k6/$figure $build r$round: $(jq -r '[.metrics | to_entries[] | select(.key | test("^http_req_duration.endpoint")) |
    "\(.key | sub("http_req_duration"; "")) med=\(.value.values.med) p99=\(.value.values["p(99)"])"] | join(" ")' "$dir/$build-r$round.json" 2>&1 | cut -c1-400 || true)"
}

k6() {
  curl -fsSL -o "$T/k6.tar.gz" "https://github.com/grafana/k6/releases/download/$K6_VERSION/k6-$K6_VERSION-linux-amd64.tar.gz"
  sha256sum "$T/k6.tar.gz" | tee -a "$OUT/builds.txt"
  tar -xzf "$T/k6.tar.gz" -C "$T" --strip-components=1 "k6-$K6_VERSION-linux-amd64/k6"
  "$T/k6" version | tee -a "$OUT/builds.txt"
  # The scenarios are those of this branch, which are those of main. A file beside
  # each asks k6 for the times of each kind of request; it changes nothing else.
  rm -rf "$T/k6-scripts"
  cp -r "$HERE/../../loadtest/k6" "$T/k6-scripts"
  local script name
  for script in "$T"/k6-scripts/0*.js; do
    name="$(basename "$script")"
    {
      sed "s|SCRIPT|$name|" "$HERE/k6_times.js"
      echo "export { $(grep -oE '^export function [A-Za-z_]+' "$script" | awk '{print $3}' | paste -sd, - || true) } from \"./$name\";"
      if grep -q "^export default" "$script"; then echo "export { default } from \"./$name\";"; fi
    } > "$T/k6-scripts/zz_$name"
  done
  local n d=25s
  n="$(rounds 3)"
  # The scenarios last five minutes each as they are. Here each has 25 seconds, so
  # that both builds have three turns in twenty minutes.
  if [ "$SMOKE" = true ]; then d=8s; fi
  date -u +"k6 begins %T"
  turns "$n" scenario 01-sustained 01_sustained_throughput.js "DURATION=$d"
  turns "$n" scenario 02-burst 02_burst_10k_10s.js "DRAIN_DURATION=$d"
  turns "$n" scenario 03-many-workers 03_many_workers.js "DURATION=$d"
  turns "$n" scenario 04-prefill 04_prefill_queue.js
  turns "$n" scenario 05-mixed-priorities 05_mixed_priorities.js "DURATION=$d"
  turns "$n" scenario 06-delayed 06_delayed_tasks.js "DURATION=$d" MAX_DELAY_SECONDS=10
  date -u +"k6 ends %T"
}

case "$1" in
  machine | node | cluster | procs | ids | k6) "$1" ;;
  tls) tls_only ;;
  build)
    shift
    build "$@"
    ;;
  *)
    echo "unknown: $1" >&2
    exit 2
    ;;
esac
