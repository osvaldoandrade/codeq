#!/usr/bin/env bash
# Makes or removes the three small volumes that the scenarios of internal/chaos
# fill (docs/resilience.md): one for the data directory of each node.
#
#   scripts/chaos-volumes.sh up <directory> [MiB]   prints the value of -chaos.volumes
#   scripts/chaos-volumes.sh down <directory>
#
# On Linux a volume is a tmpfs, which needs sudo. On macOS it is a disk image,
# which needs nothing. Each holds 96 MiB unless told otherwise, which is enough
# for the scenario that fills one for seconds. A round of the soak needs more:
# after ten minutes of the workload a node with three shards has written about
# 100 MiB. The memory of a tmpfs is only taken for what is on the volume.
set -euo pipefail

usage() {
  echo "usage: $0 up <directory> [MiB] | down <directory>" >&2
  exit 2
}

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
  usage
fi
action="$1"
size_mib="${3:-96}"
case "$size_mib" in
  '' | *[!0-9]*) usage ;;
esac
mkdir -p "$2"
root="$(cd "$2" && pwd -P)"

# mounted says whether a directory is the mount point of a volume, on macOS. It
# takes all that mount prints before it looks. In a pipe, a grep that ends at
# its first match can leave mount with nobody to write to, and under pipefail a
# volume that is mounted would then pass for one that is not.
mounted() {
  local list
  list="$(mount)"
  case "$list" in
    *" on $1 "*) return 0 ;;
    *) return 1 ;;
  esac
}

up() {
  local n dir
  for n in 1 2 3; do
    dir="$root/n$n"
    mkdir -p "$dir"
    case "$(uname -s)" in
      Linux)
        if ! mountpoint -q "$dir"; then
          sudo mount -t tmpfs -o "size=${size_mib}m,uid=$(id -u),gid=$(id -g),mode=0755" tmpfs "$dir"
        fi
        ;;
      Darwin)
        if ! mounted "$dir"; then
          rm -f "$root/n$n.dmg"
          hdiutil create -quiet -size "${size_mib}m" -fs HFS+ -volname "codeq-chaos-$n" "$root/n$n.dmg"
          hdiutil attach -quiet -nobrowse -mountpoint "$dir" "$root/n$n.dmg"
        fi
        ;;
      *)
        echo "$0: no small volumes on $(uname -s)" >&2
        exit 1
        ;;
    esac
  done
  echo "$root/n1,$root/n2,$root/n3"
}

down() {
  local n dir
  for n in 1 2 3; do
    dir="$root/n$n"
    case "$(uname -s)" in
      Linux)
        if mountpoint -q "$dir"; then
          sudo umount "$dir"
        fi
        ;;
      Darwin)
        if mounted "$dir"; then
          hdiutil detach -quiet "$dir"
        fi
        rm -f "$root/n$n.dmg"
        ;;
    esac
    rmdir "$dir" 2>/dev/null || true
  done
}

case "$action" in
  up) up ;;
  down) down ;;
  *) usage ;;
esac
