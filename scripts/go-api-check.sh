#!/usr/bin/env bash
# go-api-check.sh [release]
#
# Compares the Go packages under pkg/ with those of the last release, and fails when a
# program that builds with that release no longer builds with this commit: a name is
# gone, has another type, or an interface has a new method (docs/compatibility.md,
# "The Go packages"). "make go-api-check" installs the apidiff that it needs.
#
# That promise begins with v1.0.0, so there is nothing to compare while the last
# release is older. A release that is named as the argument is compared whatever its
# version, which shows what the check finds.
#
# A fix for a security hole may have to break a program. Then write the line that the
# check prints into scripts/go-api-accepted.txt, with the reason above it.
set -euo pipefail

cd "$(dirname "$0")/.."
accepted=scripts/go-api-accepted.txt
work="$PWD/bin/go-api"

release="${1:-}"
if [[ -z "$release" ]]; then
  release="$(scripts/release/previous.sh)"
  if [[ "$release" == v0.* ]]; then
    echo "$release is older than v1.0.0, the first release whose Go packages the later ones keep: nothing to compare"
    exit 0
  fi
fi

# apidiff names every internal package that it leaves out, twice for each side.
quiet() {
  "$@" 2>&1 | { grep -v '^Ignoring internal package ' || true; }
}

module="$(go list -m)"
before="$(mktemp -d)"
trap 'rm -rf "$before"' EXIT
mkdir -p "$work"
git archive "$release" | tar -x -C "$before"
(cd "$before" && quiet apidiff -m -w "$work/release.export" "$module")
quiet apidiff -m -w "$work/head.export" "$module"
quiet apidiff -m -incompatible "$work/release.export" "$work/head.export" >"$work/changes.txt"

# The programs under cmd/ and examples/ are packages too, which nobody imports.
broken="$(grep -E "^- (\./pkg/|package $module/pkg/)" "$work/changes.txt" | grep -v -x -F -f "$accepted" || true)"
if [[ -n "$broken" ]]; then
  echo "A program that builds with $release does not build with this commit:"
  echo "$broken"
  echo "Only a major release takes a name away or changes it. Take the change back, and"
  echo "deprecate the name if it has to go (CONTRIBUTING.md, \"Deprecating something\")."
  exit 1
fi
echo "pkg/: keeps the programs of $release building"
