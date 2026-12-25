#!/usr/bin/env bash
# verify.sh <directory of the files> <image>
#
# Checks the files and the image of a release by the commands that
# docs/security/verifying-a-release.md gives to its users. The release workflow
# runs it before anything is public, with the variables of a workflow:
# GITHUB_REPOSITORY, and GITHUB_WORKFLOW_REF for the name in the signatures.
set -euo pipefail

usage="usage: verify.sh <directory of the files> <image>"
dir="${1:?$usage}"
image="${2:?$usage}"
scripts="$(cd "$(dirname "$0")" && pwd)"
binaries="$("$scripts/build.sh" --list)"
sums=SHA256SUMS.txt
signature="$sums.sigstore.json"

cd "$dir"
shasum -a 256 --check --strict "$sums"
for file in *; do
  if [[ "$file" != "$sums" && "$file" != "$signature" ]] &&
    ! awk -v file="$file" '$2 == file { found = 1 } END { exit !found }' "$sums"; then
    echo "verify.sh: $sums does not list $file" >&2
    exit 1
  fi
done

signer=(
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
  --certificate-identity "https://github.com/$GITHUB_WORKFLOW_REF"
)
cosign verify-blob "${signer[@]}" --bundle "$signature" "$sums"
cosign verify "${signer[@]}" "$image" >/dev/null

# attested <file or oci://image> [<option of gh>...]
attested() {
  # Without the list of the files, which it is called in a loop over.
  gh attestation verify "$@" --repo "$GITHUB_REPOSITORY" \
    --signer-workflow "${GITHUB_WORKFLOW_REF%@*}" --source-ref "${GITHUB_WORKFLOW_REF#*@}" </dev/null
}
sbom=(--predicate-type https://spdx.dev/Document/v2.3)

"$scripts/compare-server.sh" "$image" . amd64 arm64

while read -r _ file; do
  attested "$file"
done <"$sums"
for name in $binaries; do
  attested "$name" "${sbom[@]}"
done
attested "oci://$image"
attested "oci://$image" "${sbom[@]}"
