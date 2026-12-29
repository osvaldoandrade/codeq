#!/usr/bin/env bash
# Fuzzes every fuzz target of the module, one after the other, for a fixed time
# each. The targets are found in the test files, so a new one needs no entry
# anywhere.
#
#   scripts/fuzz.sh [time]      time for each target, as -fuzztime takes it: 10s
#
# An input that fails is written to testdata/fuzz/<target>/ beside the test, and
# `go test` runs it from then on.
set -euo pipefail

fuzztime="${1:-10s}"
go="${GO:-go}"
cd "$(dirname "$0")/.."

targets="$(grep -rnE --include='*_test.go' '^func Fuzz[A-Za-z0-9_]+\(' . | sed -E 's#^\./([^:]+)/[^/:]+:[0-9]+:func (Fuzz[A-Za-z0-9_]+)\(.*#\1 \2#' | sort)"
if [ -z "$targets" ]; then
  echo "$0: found no fuzz target" >&2
  exit 1
fi

count="$(printf '%s\n' "$targets" | wc -l | tr -d ' ')"
echo "fuzzing $count targets for $fuzztime each"
failed=0
while read -r dir target; do
  echo "== ./$dir $target"
  if ! "$go" test "./$dir" -run '^$' -fuzz "^${target}\$" -fuzztime="$fuzztime"; then
    failed=$((failed + 1))
  fi
done <<<"$targets"

if [ "$failed" -gt 0 ]; then
  echo "$0: $failed of $count targets failed" >&2
  exit 1
fi
