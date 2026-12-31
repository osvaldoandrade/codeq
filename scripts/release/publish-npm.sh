#!/usr/bin/env bash
# publish-npm.sh <tag>
#
# Publishes the npm package of a release and installs it once. A version that
# the registry has already is not published again.
set -euo pipefail

tag="${1:?usage: publish-npm.sh <tag>}"
version="${tag#v}"
package=@osvaldoandrade/codeq

# versions prints those on the registry, as a list in JSON.
versions() {
  npm view "$package" versions --json --prefer-online | jq '[.] | flatten'
}
# Both print true or false.
is_published() {
  versions | jq --arg version "$version" 'index($version) != null'
}
is_highest() {
  versions | jq --arg version "$version" '
    def numbers: split(".") | map(tonumber);
    map(select(test("^[0-9]+[.][0-9]+[.][0-9]+$")) | numbers) | max <= ($version | numbers)
  '
}

cd "$(dirname "$0")/../../npm"
published="$(is_published)"
if [[ "$published" == true ]]; then
  echo "$package@$version is on the registry already"
else
  # An installation without a version takes the one that is tagged "latest", and
  # npm moves that tag to whatever is published without a tag of its own.
  dist_tag=next
  if [[ "$version" != *-rc.* ]]; then
    highest="$(is_highest)"
    dist_tag=latest
    if [[ "$highest" != true ]]; then
      dist_tag="release-${version%.*}"
    fi
  fi
  npm version --no-git-tag-version --allow-same-version "$version"
  npm publish --access public --provenance --tag "$dist_tag"
fi

# The registry takes its time until it lists a new version, two minutes for v1.0.0,
# and an installation before that is told that there is no such version.
for ((waited = 0; waited < 600; waited += 10)); do
  published="$(is_published)"
  if [[ "$published" == true ]]; then
    break
  fi
  sleep 10
done
if [[ "$published" != true ]]; then
  echo "publish-npm.sh: the registry does not list $package@$version ten minutes after it took it; run the job again, it installs what is published" >&2
  exit 1
fi

prefix="$(mktemp -d)"
trap 'rm -rf "$prefix"' EXIT
# npm 12 runs the script that downloads the binary only with this permission.
npm install --global --prefix "$prefix" --prefer-online --allow-scripts="$package" "$package@$version"
said="$("$prefix/bin/codeq" version)"
echo "$said"
if [[ "$said" != "codeq version $version "* ]]; then
  echo "publish-npm.sh: $package@$version installs another version" >&2
  exit 1
fi
