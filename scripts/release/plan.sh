#!/usr/bin/env bash
# plan.sh <tag>
#
# Prints what the binaries and the image of a release of the checked out commit
# are stamped with, as lines of name=value: the version, the commit and the
# build time.
#
# The build time is the time of the commit. With it, the same commit gives the
# same bytes whoever builds it, and whenever.
set -euo pipefail

tag="${1:?usage: plan.sh <tag>}"
if ! [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$ ]]; then
  echo "plan.sh: '$tag' is not a release tag: vX.Y.Z or vX.Y.Z-rc.N" >&2
  exit 1
fi

commit="$(git rev-parse --verify 'HEAD^{commit}')"
# A tag that does not exist yet can be tried out on any commit.
if tagged="$(git rev-parse --quiet --verify "refs/tags/$tag^{commit}")" && [[ "$tagged" != "$commit" ]]; then
  echo "plan.sh: $tag is commit $tagged, and commit $commit is checked out" >&2
  exit 1
fi
built_at="$(TZ=UTC git show --no-patch --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ HEAD)"

echo "version=${tag#v}"
echo "commit=$commit"
echo "built_at=$built_at"
