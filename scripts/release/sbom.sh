#!/usr/bin/env bash
# sbom.sh <tag> <directory of the binaries> <image> <directory to write to>
#
# Writes a software bill of materials (SPDX, as JSON) for each binary of a
# release, and for the image on each of its platforms. It runs syft
# (https://github.com/anchore/syft), or the program that SYFT names.
set -euo pipefail

usage="usage: sbom.sh <tag> <directory of the binaries> <image> <directory to write to>"
tag="${1:?$usage}"
binaries="${2:?$usage}"
image="${3:?$usage}"
out="${4:?$usage}"

mkdir -p "$out"

# describe <source> <name> [<option of syft>...]
describe() {
  local source="$1" name="$2"
  shift 2
  "${SYFT:-syft}" scan "$source" "$@" --quiet \
    --source-name "$name" --source-version "${tag#v}" --output "spdx-json=$out/$name.spdx.json"
  # syft is content with a file that it cannot read anything from.
  if ! jq --exit-status 'any(.packages[]; .name == "github.com/osvaldoandrade/codeq")' "$out/$name.spdx.json" >/dev/null; then
    echo "sbom.sh: syft did not find codeQ in $source" >&2
    exit 1
  fi
}

names="$("$(dirname "$0")/build.sh" --list)"
for name in $names; do
  describe "file:$binaries/$name" "$name"
done
for arch in amd64 arm64; do
  describe "registry:$image" "codeq-service-linux-$arch" --platform "linux/$arch"
done
