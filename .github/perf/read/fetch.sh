#!/bin/bash
# fetch.sh <run id> [<directory>]: every artifact of the run into a directory of its own
# under <directory>/<run id>/, which is raw/ beside the directory of this script unless
# it is given. An artifact that is there already is left alone.
set -eu
run="$1"
raw="${2:-$(cd "$(dirname "$0")/.." && pwd)/raw}/$run"
mkdir -p "$raw"
gh api "repos/osvaldoandrade/codeq/actions/runs/$run/artifacts?per_page=100" --jq '.artifacts[].name' | sort | while read -r name; do
  case "$name" in perf-[a-z0-9]*-[a-z]) ;; *) echo "skip $name"; continue ;; esac
  if [ -d "$raw/$name" ]; then continue; fi
  mkdir "$raw/$name"
  gh run download "$run" -R osvaldoandrade/codeq -n "$name" -D "$raw/$name" > /dev/null
  echo "$name $(du -sh "$raw/$name" | cut -f1)"
done
