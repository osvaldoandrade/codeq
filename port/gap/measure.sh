#!/usr/bin/env bash
# Measures which code of the Go server the suites reach that talk to a server process.
#
#   port/gap/measure.sh [suite...]     conformance and chaos; both without an argument
#
# The result is $GAP_DIR/outside.out, a coverage profile of the server alone, and one profile
# for each suite beside it. GAP_DIR is target/gap by default. Then, for what is not in it:
#
#   python3 port/gap/gap.py --reached          which rules of port/gap/*.md a suite reaches now
#   python3 port/gap/gap.py --uncovered UNIT   the code that no suite reaches
#
# A suite that was measured before counts as long as the server is the same. After a change
# of the Go code its counters are left out, until it has been measured again.
#
# CHAOS_ARGS has more arguments for the scenarios, such as '-run KillLeader'. A suite that
# fails has its counters all the same: its profile is written, and the script ends with 1.
set -euo pipefail

cd "$(dirname "$0")/../.."
out="${GAP_DIR:-$PWD/target/gap}"
[ "$#" -gt 0 ] || set -- conformance chaos
mkdir -p "$out"

# The server of cmd/server, which writes its counters while it runs as well. Without the
# commit in it, the same code is the same build.
go build -buildvcs=false -cover -covermode=atomic -coverpkg=./... -o "$out/real/codeq-server" ./port/gap/server
build="$(go tool buildid "$out/real/codeq-server")"

# suite runs a command with a server that writes its counters into a directory of that suite.
# The harnesses give a server an environment of their own, so the directory comes from a
# script in its place. It becomes the server: a signal reaches the right process.
status=0
suite() {
  local name="$1" counters="$out/$1" started=$SECONDS
  shift
  rm -rf "$counters"
  mkdir -p "$counters/counters" "$counters/bin"
  printf '#!/bin/sh\nGOCOVERDIR="%s" exec "%s" "$@"\n' "$counters/counters" "$out/real/codeq-server" > "$counters/bin/codeq-server"
  chmod +x "$counters/bin/codeq-server"
  echo "$build" > "$counters/build"
  "$@" > "$counters/test.log" 2>&1 || { status=1; echo "$name has failed tests: $counters/test.log" >&2; }
  if [ -z "$(find "$counters/counters" -name 'covcounters.*' -print -quit)" ]; then
    echo "$name has not started the server" >&2
    status=1
    return
  fi
  go tool covdata textfmt -i="$counters/counters" -o "$out/$name.out"
  echo "$name: $((SECONDS - started)) s, $(go tool covdata percent -i="$counters/counters" | wc -l | tr -d ' ') packages, $out/$name.out"
}

for name in "$@"; do
  case "$name" in
    conformance)
      suite conformance env CODEQ_SERVER_BIN="$out/conformance/bin/codeq-server" go test -count=1 -v ./conformance/...
      ;;
    chaos)
      read -ra more <<< "${CHAOS_ARGS:-}"
      suite chaos go test -tags chaos -count=1 -timeout=60m -v ./internal/chaos -chaos.server="$out/chaos/bin/codeq-server" "${more[@]+"${more[@]}"}"
      ;;
    *)
      echo "there is no suite $name" >&2
      exit 2
      ;;
  esac
done

# One profile of all the suites that were measured with this build, now or before. The counters
# of another one would go to lines that have moved.
inputs=''
for name in conformance chaos; do
  counters="$out/$name/counters"
  [ -n "$(find "$counters" -name 'covcounters.*' -print -quit 2>/dev/null)" ] || continue
  if [ "$(cat "$out/$name/build" 2>/dev/null)" != "$build" ]; then
    echo "$name was measured with another build of the server and does not count: measure it again" >&2
    continue
  fi
  inputs="$inputs${inputs:+,}$counters"
done
if [ -z "$inputs" ]; then
  echo "no suite was measured" >&2
  exit 1
fi
go tool covdata textfmt -i="$inputs" -o "$out/outside.out"
echo "all: $out/outside.out"
exit "$status"
