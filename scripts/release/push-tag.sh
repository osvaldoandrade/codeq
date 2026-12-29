#!/usr/bin/env bash
# push-tag.sh <tag> [<reason>]
#
# Puts an annotated tag on the checked out commit, in the repository that it was
# cloned from. The reason is for a release that does not wait for the long tests:
# it becomes a line in the message of the tag, where the release workflow looks
# for it (internal/tools/release/tag.go).
#
# A tag that is on this commit already is fine, so that a run that broke off can
# be repeated. A tag never moves to another commit, and its message stays.
set -euo pipefail

tag="${1:?usage: push-tag.sh <tag> [<reason>]}"
urgent="${2:+Urgent: $2}"
commit="$(git rev-parse --verify 'HEAD^{commit}')"

# An annotated tag is an object of its own; the line with ^{} names its commit.
tagged="$(git ls-remote origin "refs/tags/$tag" "refs/tags/$tag^{}" | awk 'END { print $1 }')"
if [[ -z "$tagged" ]]; then
  # The name and the address that GitHub gives to what a workflow does.
  export GIT_COMMITTER_NAME="github-actions[bot]"
  export GIT_COMMITTER_EMAIL="41898282+github-actions[bot]@users.noreply.github.com"
  # One of this name that only this clone has is replaced.
  git tag --annotate --force -m "$tag" ${urgent:+-m "$urgent"} "$tag" "$commit"
  git push origin "refs/tags/$tag"
elif [[ "$tagged" == "$commit" ]]; then
  echo "$tag is on commit $commit already"
  if [[ -n "$urgent" ]]; then
    # A plain tag has no message, and the release would wait.
    git fetch --quiet origin "refs/tags/$tag"
    if ! git cat-file tag FETCH_HEAD 2>/dev/null | grep "^Urgent: ." >/dev/null; then
      echo "push-tag.sh: it does not say why it is urgent. If $tag is not released yet, delete the tag and run this again: git push --delete origin $tag" >&2
      exit 1
    fi
  fi
else
  echo "push-tag.sh: $tag is on commit $tagged already, not on $commit" >&2
  exit 1
fi
