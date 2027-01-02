#!/usr/bin/env bash
# Shows the defects of the Go server that the reading of its code has found. Every test here
# fails as long as its defect is there. They look inside, so each belongs to the package
# that it is about; go test -overlay puts them there for one run, and no tracked file
# changes.
#
#   port/gap/defects/run.sh
set -euo pipefail

cd "$(dirname "$0")/../../.."
here=$PWD/port/gap/defects
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# A start that fails closes the port for workers again less than a millisecond after it has
# opened it. This gives a worker 20 ms to get in.
stream=internal/bootstrap/server/application_pebble.go
sed 's/^\tproducerStream, err := startProducerStreamServer(/\ttime.Sleep(20 * time.Millisecond)\n&/' "$stream" >"$work/wider.go"
if cmp -s "$stream" "$work/wider.go"; then
  echo "$stream does not open the port for producers where it did" >&2
  exit 2
fi

cat >"$work/overlay.json" <<JSON
{"Replace": {
  "$PWD/internal/storage/adapter/pebble/defect_test.go": "$here/store_test.go.txt",
  "$PWD/internal/raft/defect_test.go": "$here/raft_test.go.txt",
  "$PWD/internal/bootstrap/server/defect_test.go": "$here/server_test.go.txt",
  "$PWD/internal/application/schedules/defect_test.go": "$here/schedules_test.go.txt",
  "$PWD/$stream": "$work/wider.go"
}}
JSON
go test -overlay "$work/overlay.json" -count=1 -run '^TestDefect' \
  ./internal/storage/adapter/pebble ./internal/raft ./internal/bootstrap/server ./internal/application/schedules 2>&1 |
  grep -E '^ *(--- |defect_test.go|ok|FAIL|#)|^\./|^internal/'
