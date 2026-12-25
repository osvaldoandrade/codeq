#!/usr/bin/env sh
set -eu

# codeq install script
#
# Downloads the codeq CLI of a release from GitHub, checks it against the
# SHA256SUMS.txt of that release and installs it. A download that cannot be
# checked, or that does not match, is refused: the script says why, exits with
# status 1 and leaves the install directory as it was.
#
# Usage (typical):
#   curl -fsSL https://raw.githubusercontent.com/osvaldoandrade/codeq/main/install.sh | sh
#
# Overrides:
#   CODEQ_INSTALL_MODE=auto|binary|source   # default: auto
#   CODEQ_INSTALL_REPO=osvaldoandrade/codeq # owner/repo on github.com
#   CODEQ_INSTALL_REF=vX.Y.Z|latest         # release tag, or any git ref in source mode
#   CODEQ_INSTALL_DIR=/custom/bin           # destination directory
#   CODEQ_GITHUB_TOKEN=<pat>                # optional, raises GitHub API rate limit
#   CODEQ_INSTALL_NO_PROFILE=1              # skip shell-profile PATH updates
#
# Mode binary installs the binary of a release. Mode source clones the
# repository and builds the CLI, which takes git and go. Mode auto installs the
# binary, and builds from source only when there is no release to install: the
# platform has no binary, the ref is not a release tag, or the latest release
# cannot be determined. It does not build from source because a check failed.

info() {
  echo "[codeq] $*"
}

# fail prints an error, one line for each argument, and ends the script.
fail() {
  echo "[codeq] error: $1" >&2
  shift
  for line in "$@"; do
    echo "[codeq]   $line" >&2
  done
  exit 1
}

# refuse ends the script because a download did not pass the checks.
refuse() {
  fail "$@" "Nothing was installed."
}

have_cmd() {
  command -v "$1" >/dev/null 2>&1
}

need_cmd() {
  have_cmd "$1" || fail "missing required command: $1"
}

# cleanup removes what the script created outside of its result. It runs on
# every way out, an interrupted download included.
cleanup() {
  [ -z "$stage" ] || rm -rf "$stage"
  [ -z "$work" ] || rm -rf "$work"
}

# make_work_dir sets work to a new directory that nobody else can write to.
make_work_dir() {
  if have_cmd mktemp && work="$(mktemp -d "${TMPDIR:-/tmp}/codeq-install.XXXXXX" 2>/dev/null)"; then
    return 0
  fi
  # Without -p, mkdir fails when somebody else has put something there.
  work="${TMPDIR:-/tmp}/codeq-install.$$"
  if ! (umask 077 && mkdir "$work") 2>/dev/null; then
    work=""
    fail "cannot create a temporary directory in ${TMPDIR:-/tmp}"
  fi
}

detect_os() {
  case "$(uname -s 2>/dev/null || echo unknown)" in
    Linux*)   echo "linux" ;;
    Darwin*)  echo "darwin" ;;
    MINGW*|MSYS*|CYGWIN*) echo "windows" ;;
    *)        echo "" ;;
  esac
}

detect_arch() {
  case "$(uname -m 2>/dev/null || echo unknown)" in
    x86_64|amd64) echo "amd64" ;;
    aarch64|arm64) echo "arm64" ;;
    *) echo "" ;;
  esac
}

detect_install_dir() {
  if [ -n "${CODEQ_INSTALL_DIR:-}" ]; then
    echo "$CODEQ_INSTALL_DIR"
    return 0
  fi

  # Prefer a writable directory already in PATH.
  old_ifs="$IFS"
  IFS=":"
  for d in $PATH; do
    if [ -n "$d" ] && [ -d "$d" ] && [ -w "$d" ]; then
      IFS="$old_ifs"
      echo "$d"
      return 0
    fi
  done
  IFS="$old_ifs"

  if [ -n "${HOME:-}" ]; then
    if [ -d "$HOME/.local/bin" ] || mkdir -p "$HOME/.local/bin" 2>/dev/null; then
      if [ -w "$HOME/.local/bin" ]; then
        echo "$HOME/.local/bin"
        return 0
      fi
    fi
    if [ -d "$HOME/bin" ] || mkdir -p "$HOME/bin" 2>/dev/null; then
      if [ -w "$HOME/bin" ]; then
        echo "$HOME/bin"
        return 0
      fi
    fi
  fi

  echo "/usr/local/bin"
}

append_path_line() {
  file="$1"
  dir="$2"
  line="export PATH=\"$dir:\$PATH\""
  if have_cmd grep; then
    if [ -f "$file" ] && grep -F "$dir" "$file" >/dev/null 2>&1; then
      return 0
    fi
  fi
  mkdir -p "$(dirname "$file")" >/dev/null 2>&1 || true
  {
    echo ""
    echo "# Added by codeq installer"
    echo "$line"
  } >>"$file"
}

# fetch downloads the URL $1 into the file $2, asking for the media type $3.
# $4 is a GitHub token to send, if any. It uses curl if available, otherwise
# wget, and reports a transfer that ended early as a failure.
fetch() {
  url="$1"
  dest="$2"
  accept="$3"
  token="${4:-}"

  if have_cmd curl; then
    set -- curl -fsSL --proto '=https' --connect-timeout 30 --retry 3 -o "$dest" \
      -H "User-Agent: codeq-install-sh" -H "Accept: $accept"
    [ -z "$token" ] || set -- "$@" -H "Authorization: Bearer $token"
    "$@" "$url"
    return
  fi

  if have_cmd wget; then
    set -- wget -q -T 60 -O "$dest" \
      --header="User-Agent: codeq-install-sh" --header="Accept: $accept"
    [ -z "$token" ] || set -- "$@" --header="Authorization: Bearer $token"
    "$@" "$url"
    return
  fi

  echo "[codeq] neither curl nor wget is available" >&2
  return 1
}

# find_release sets tag to the release to install. When there is none it
# returns 1 and says why in no_release.
find_release() {
  if [ -z "$os" ] || [ -z "$arch" ]; then
    no_release="there is no binary for this platform ($(uname -sm 2>/dev/null || echo unknown))"
    return 1
  fi
  case "$ref" in
    latest) ;;
    v[0-9]*)
      tag="$ref"
      return 0
      ;;
    *)
      no_release="'$ref' is not the tag of a release"
      return 1
      ;;
  esac

  info "looking up the latest release"
  no_release="the latest release of $repo could not be determined"
  # The token goes to the API only: a public download does not need it, and
  # its redirect leads to another host.
  fetch "https://api.github.com/repos/$repo/releases/latest" "$work/release.json" \
    "application/vnd.github+json" "${CODEQ_GITHUB_TOKEN:-${GITHUB_TOKEN:-}}" || return 1
  # Extract tag_name without requiring jq. Match the first occurrence.
  tag="$(sed -n 's/.*"tag_name":[[:space:]]*"\([^"]*\)".*/\1/p' "$work/release.json" | head -n 1)"
  case "$tag" in
    '' | *[!A-Za-z0-9._+-]*) return 1 ;;
  esac
}

# sha256 prints the checksum of its input, and whatever the tool adds to it.
sha256() {
  if have_cmd sha256sum; then
    sha256sum
  else
    shasum -a 256
  fi
}

is_sha256() {
  [ "${#1}" -eq 64 ] || return 1
  case "$1" in
    *[!0-9a-f]*) return 1 ;;
  esac
}

# read_checksum sets expected to the checksum that the file $1 lists for the
# asset. Every line of it has to be "<checksum>  <name>", as sha256sum writes
# it: an error page or half a file is not a list of checksums, whatever it says
# about this asset.
read_checksum() {
  malformed="SHA256SUMS.txt of $tag is malformed, so $asset cannot be checked"
  expected=""
  number=0
  while IFS= read -r line; do
    number=$((number + 1))
    sum="${line%% *}"
    name="${line#"$sum"}"
    case "$name" in
      "  "* | " *"*) name="${name#??}" ;;
      *) name="" ;;
    esac
    # The files of releases up to v0.6.0 are listed as dist/<name>.
    name="${name#dist/}"
    case "$name" in
      '' | *[!A-Za-z0-9._+-]*) sum="" ;;
    esac
    is_sha256 "$sum" || refuse "$malformed" "line $number is not a checksum and a file name"
    if [ "$name" = "$asset" ]; then
      [ -z "$expected" ] || refuse "$malformed" "it lists $asset twice"
      expected="$sum"
    fi
  done <"$1"
  # What is left in line has no line end: the file was cut off.
  [ -z "$line" ] || refuse "$malformed" "it ends in the middle of a line"
  [ -n "$expected" ] || refuse "SHA256SUMS.txt of $tag does not list $asset, so it cannot be checked"
}

# install_file installs the file $1 as codeq. The program gets its name by a
# rename, as the last step, so whoever runs codeq finds the old one or the new
# one and never half of it.
install_file() {
  install_dir="$(detect_install_dir)"
  dest="$install_dir/codeq$exe"
  info "installing to: $dest"
  hint="Set CODEQ_INSTALL_DIR to a directory that you can write to."
  mkdir -p "$install_dir" || fail "cannot create $install_dir" "$hint"
  [ ! -d "$dest" ] || fail "$dest is a directory"
  stage="$install_dir/.codeq-install.$$"
  if ! (umask 077 && mkdir "$stage"); then
    stage=""
    fail "cannot write to $install_dir" "$hint"
  fi
  if ! { cp "$1" "$stage/codeq$exe" &&
    chmod 0755 "$stage/codeq$exe" &&
    mv -f "$stage/codeq$exe" "$dest"; }; then
    fail "cannot write $dest"
  fi
}

# install_release installs the binary of the release tag.
install_release() {
  asset="codeq-$os-$arch$exe"
  info "release: $tag"
  have_cmd sha256sum || have_cmd shasum ||
    refuse "neither sha256sum nor shasum is available, so $asset cannot be checked" \
      "Install one of them, or build from source with CODEQ_INSTALL_MODE=source."

  base="https://github.com/$repo/releases/download/$tag"
  fetch "$base/SHA256SUMS.txt" "$work/SHA256SUMS.txt" "application/octet-stream" ||
    refuse "SHA256SUMS.txt of $tag could not be downloaded, so $asset cannot be checked" \
      "Is it a release? See https://github.com/$repo/releases"
  read_checksum "$work/SHA256SUMS.txt"

  info "downloading: $base/$asset"
  fetch "$base/$asset" "$work/$asset" "application/octet-stream" ||
    refuse "$asset of $tag could not be downloaded completely"

  actual="$(sha256 <"$work/$asset")" || refuse "the checksum of $asset could not be computed"
  actual="${actual%% *}"
  [ "$actual" = "$expected" ] ||
    refuse "the checksum of $asset is not the one in SHA256SUMS.txt of $tag" \
      "expected: $expected" \
      "got:      $actual"
  info "checksum matches: $actual"

  install_file "$work/$asset"
  installed="codeq $tag"
}

# install_source builds the CLI from the source at ref.
install_source() {
  need_cmd git
  need_cmd go

  src="$work/src"
  clone_url="https://github.com/$repo.git"
  # Fetching the one ref works for a branch, a tag and a commit.
  rev="$ref"
  [ "$rev" != "latest" ] || rev="HEAD"
  info "fetching $rev of $clone_url"
  git init --quiet "$src" || fail "cannot create a repository in $src"
  git -C "$src" fetch --quiet --depth 1 "$clone_url" "$rev" ||
    fail "cannot fetch $rev of $clone_url"
  git -C "$src" checkout --quiet FETCH_HEAD || fail "cannot check out $rev"

  info "building"
  (cd "$src" && go build -o "$work/codeq$exe" ./cmd/codeq) || fail "the build failed"

  install_file "$work/codeq$exe"
  installed="codeq built from $rev"
}

# update_path makes sure that the next shell finds the install directory.
update_path() {
  case ":$PATH:" in
    *":$install_dir:"*) return 0 ;;
  esac
  info "note: '$install_dir' is not in PATH for this shell."
  if [ "${CODEQ_INSTALL_NO_PROFILE:-}" = "1" ] || [ -z "${HOME:-}" ]; then
    info "add it (bash/zsh): export PATH=\"$install_dir:\$PATH\""
    return 0
  fi
  shell_name="$(basename "${SHELL:-sh}")"
  append_path_line "$HOME/.profile" "$install_dir"
  if [ "$shell_name" = "zsh" ]; then
    append_path_line "$HOME/.zprofile" "$install_dir"
  fi
  if [ "$shell_name" = "bash" ]; then
    append_path_line "$HOME/.bashrc" "$install_dir"
    append_path_line "$HOME/.bash_profile" "$install_dir"
  fi
  info "updated your shell profile(s). Open a new terminal or run:"
  echo "  export PATH=\"$install_dir:\$PATH\""
}

main() {
  # In other locales a range like [a-f] can match more than it says.
  LC_ALL=C
  export LC_ALL

  repo="${CODEQ_INSTALL_REPO:-osvaldoandrade/codeq}"
  ref="${CODEQ_INSTALL_REF:-latest}"
  mode="${CODEQ_INSTALL_MODE:-auto}"
  os="$(detect_os)"
  arch="$(detect_arch)"
  exe=""
  [ "$os" != "windows" ] || exe=".exe"

  work=""
  stage=""
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM

  case "$mode" in
    auto)
      make_work_dir
      if find_release; then
        install_release
      else
        info "$no_release"
        info "falling back to source build"
        install_source
      fi
      ;;
    binary)
      make_work_dir
      find_release || fail "$no_release"
      install_release
      ;;
    source)
      make_work_dir
      install_source
      ;;
    *)
      fail "CODEQ_INSTALL_MODE must be one of: auto, binary, source (got '$mode')"
      ;;
  esac

  update_path
  info "done: $installed installed"
}

# The only command of the script is its last line, so a script that arrives cut
# off at any point does nothing.
main "$@"
