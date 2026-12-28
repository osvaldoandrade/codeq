#!/usr/bin/env bash
# build.sh <tag> [<binary>...]
# build.sh --list
#
# Builds the binaries of a release from the checked out commit into dist/: the
# ones that are named, or all of them. --list prints their names.
#
# The result depends on the commit and on nothing else, so anybody can build a
# binary of a release again and compare (docs/security/verifying-a-release.md).
set -euo pipefail

# The name of a binary, its main package, and the system and the architecture
# that it is for. install.sh and the npm package download the ones that are
# called codeq-<os>-<arch>.
binaries='
codeq-linux-amd64          ./cmd/codeq   linux    amd64
codeq-linux-arm64          ./cmd/codeq   linux    arm64
codeq-darwin-amd64         ./cmd/codeq   darwin   amd64
codeq-darwin-arm64         ./cmd/codeq   darwin   arm64
codeq-windows-amd64.exe    ./cmd/codeq   windows  amd64
codeq-windows-arm64.exe    ./cmd/codeq   windows  arm64
codeq-server-linux-amd64   ./cmd/server  linux    amd64
codeq-server-linux-arm64   ./cmd/server  linux    arm64
codeq-server-darwin-amd64  ./cmd/server  darwin   amd64
codeq-server-darwin-arm64  ./cmd/server  darwin   arm64
'

names() {
  awk 'NF { print $1 }' <<<"$binaries"
}

if [[ "${1:-}" == --list ]]; then
  names
  exit
fi

tag="${1:?usage: build.sh <tag> [<binary>...]}"
shift
if [[ $# -eq 0 ]]; then
  # Split into words: a name has no space.
  # shellcheck disable=SC2046
  set -- $(names)
fi

cd "$(dirname "$0")/../.."
changes="$(git status --short)"
if [[ -n "$changes" ]]; then
  echo "build.sh: the checkout has changes, so its binaries would not be those of its commit:" >&2
  echo "$changes" >&2
  exit 1
fi
plan="$(scripts/release/plan.sh "$tag")"
version="" commit="" built_at=""
eval "$plan"

# The Go version is that of the commit, whatever is installed here, and the
# settings of this machine stay out of it.
GOTOOLCHAIN="go$(cat .go-version)"
export GOTOOLCHAIN GOENV=off GOFLAGS='' CGO_ENABLED=0
here="$(go env GOHOSTOS) $(go env GOHOSTARCH)"

mkdir -p dist
for name in "$@"; do
  package="" os="" arch=""
  read -r _ package os arch < <(awk -v name="$name" '$1 == name' <<<"$binaries") || true
  if [[ -z "$package" ]]; then
    echo "build.sh: there is no binary $name; see build.sh --list" >&2
    exit 1
  fi
  echo "building $name"
  GOOS="$os" GOARCH="$arch" go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.version=$version -X main.commit=$commit -X main.builtAt=$built_at" \
    -o "dist/$name" "$package"

  # The linker says nothing when a variable that it is to set does not exist.
  for stamp in "$version" "$commit" "$built_at"; do
    if ! grep -qaF -- "$stamp" "dist/$name"; then
      echo "build.sh: $name does not contain $stamp" >&2
      exit 1
    fi
  done
  # A binary that runs on this machine says it itself. The server does so at
  # every start, also when it goes on to refuse a flag that it does not have.
  if [[ "$os $arch" == "$here" ]]; then
    said="$("dist/$name" --version 2>&1 || true)"
    if [[ "$said" != *" $version (commit $commit, built $built_at, "* ]]; then
      echo "build.sh: $name says that it is another build: $said" >&2
      exit 1
    fi
  fi
done
