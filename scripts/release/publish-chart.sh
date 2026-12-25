#!/usr/bin/env bash
# publish-chart.sh <chart> <registry>
#
# Publishes the Helm chart of a release, codeq-<version>.tgz, below an address
# such as oci://ghcr.io/<owner>/charts, and gets it back the way users do. A
# version that the registry has already is not published again.
set -euo pipefail

usage="usage: publish-chart.sh <chart> <registry>"
chart="${1:?$usage}"
registry="${2:?$usage}"
file="${chart##*/}"
version="${file#codeq-}"
version="${version%.tgz}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
# download gets the chart of this version from the registry.
download() {
  helm pull "$registry/codeq" --version "$version" --destination "$work"
}

if download; then
  echo "$file is on the registry already"
else
  echo "$file is not on the registry yet"
  helm push "$chart" "$registry"
  download
fi
if ! cmp "$chart" "$work/$file"; then
  echo "publish-chart.sh: the registry has another chart as $file" >&2
  exit 1
fi
