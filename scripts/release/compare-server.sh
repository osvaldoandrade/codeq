#!/usr/bin/env bash
# compare-server.sh <image> <directory of the binaries> <architecture>...
#
# Fails unless the server in an image is, byte for byte, the binary that the
# release attaches. The two are built apart, so this also tells when something
# but the source of the release went into one of them.
set -euo pipefail

usage="usage: compare-server.sh <image> <directory of the binaries> <architecture>..."
image="${1:?$usage}"
binaries="${2:?$usage}"
: "${3:?$usage}"
shift 2

for arch in "$@"; do
  # The container is never started, so it can be one of another architecture.
  container="$(docker create --platform "linux/$arch" "$image")"
  trap 'docker rm "$container" >/dev/null' EXIT
  if ! docker cp "$container:/app/codeq-server" - | tar -xOf - | cmp - "$binaries/codeq-server-linux-$arch"; then
    echo "compare-server.sh: the server of $image for linux/$arch is not codeq-server-linux-$arch" >&2
    exit 1
  fi
  docker rm "$container" >/dev/null
  trap - EXIT
  echo "the server of $image for linux/$arch is codeq-server-linux-$arch"
done
