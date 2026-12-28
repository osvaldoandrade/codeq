#!/usr/bin/env bash
# proto-breaking.sh
#
# Compares the .proto files with those of the release before this commit, and fails when
# something is gone that a client of that release uses, or has another name or type
# (ADR 0017). It runs buf, whose rules are in buf.yaml.
#
# A module that the release does not have is new, and one that buf.yaml no longer names
# was removed on purpose. Neither is compared.
set -euo pipefail

cd "$(dirname "$0")/.."

release="$(scripts/release/previous.sh)"

before="$(mktemp -d)"
trap 'rm -rf "$before"' EXIT

modules="$(buf config ls-modules)"
broken=0
for module in ${modules:?buf.yaml names no module}; do
  there="$(git ls-tree --name-only "$release" -- "$module")"
  if [[ -z "$there" ]]; then
    echo "$module: new since $release"
    continue
  fi
  git archive "$release" -- "$module" | tar -x -C "$before"
  if buf breaking "$module" --against "$before/$module"; then
    echo "$module: keeps the clients of $release working"
  else
    broken=1
  fi
done
exit "$broken"
