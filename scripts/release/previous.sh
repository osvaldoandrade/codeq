#!/usr/bin/env bash
# previous.sh
#
# Prints the tag of the last release before the checked out commit. A release
# candidate is not a release.
#
# The tags of the commit itself do not count: CI also runs on the commit of a
# release that has its tag already, and a release compared with itself has no
# changes.
set -euo pipefail

own="$(git tag --points-at HEAD)"
args=(--tags --abbrev=0 --match 'v[0-9]*' --exclude 'v*-*')
for tag in $own; do
  args+=(--exclude "$tag")
done
if ! git describe "${args[@]}" 2>/dev/null; then
  echo "previous.sh: there is no tag of a release before this commit. Fetch the history with its tags:" \
    "git fetch --tags, and with --unshallow in a shallow clone" >&2
  exit 1
fi
