#!/usr/bin/env bash
# push-tag.sh <tag>
#
# Puts a tag on the checked out commit, in the repository that it was cloned
# from. A tag that is on this commit already is fine, so that a run that broke
# off can be repeated. A tag never moves to another commit.
set -euo pipefail

tag="${1:?usage: push-tag.sh <tag>}"
commit="$(git rev-parse --verify 'HEAD^{commit}')"

# An annotated tag is an object of its own; the line with ^{} names its commit.
tagged="$(git ls-remote origin "refs/tags/$tag" "refs/tags/$tag^{}" | awk 'END { print $1 }')"
if [[ -z "$tagged" ]]; then
  git push origin "$commit:refs/tags/$tag"
elif [[ "$tagged" == "$commit" ]]; then
  echo "$tag is on commit $commit already"
else
  echo "push-tag.sh: $tag is on commit $tagged already, not on $commit" >&2
  exit 1
fi
