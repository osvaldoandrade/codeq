#!/usr/bin/env bash
# chart.sh <tag> <directory to write to>
#
# Packages the Helm chart of the checked out commit as codeq-<version>.tgz, the
# chart of a release.
#
# The files come out of git with the time of the commit, and Helm 4 keeps it. So
# the same commit and the same Helm give the same bytes, whenever that is.
set -euo pipefail

usage="usage: chart.sh <tag> <directory to write to>"
tag="${1:?$usage}"
out="${2:?$usage}"

mkdir -p "$out"
out="$(cd "$out" && pwd)"
cd "$(dirname "$0")/../.."
plan="$(scripts/release/plan.sh "$tag")"
version=""
eval "$plan"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
git archive HEAD helm/codeq | tar -x -C "$work"
helm package "$work/helm/codeq" --version "$version" --app-version "$version" --destination "$out"

# The chart installs nothing until it has an identity provider.
manifests="$(helm template codeq "$out/codeq-$version.tgz" --set config.identityServiceUrl=https://issuer.example.com)"
if ! grep -qF "/codeq-service:$version\"" <<<"$manifests"; then
  echo "chart.sh: the chart does not install the image of $version" >&2
  exit 1
fi
