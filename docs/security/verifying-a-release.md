# Verifying a release

How to check that a binary, an image or the Helm chart of codeQ is the one that
the release workflow of this repository has built, what is in it, and that it
comes from the source of its tag.

This holds for v0.8.0 and later. An older release has `SHA256SUMS.txt` and
nothing else.

## What a release has

On the [release page](https://github.com/osvaldoandrade/codeq/releases):

| File | What it is |
|---|---|
| `codeq-<os>-<arch>` | The command, for Linux, macOS (`darwin`) and Windows (with `.exe`), each for `amd64` and `arm64` |
| `codeq-server-<os>-<arch>` | The server, for Linux and macOS |
| `codeq-<os>-<arch>.spdx.json`, `codeq-server-<os>-<arch>.spdx.json` | The bill of materials (SBOM) of that binary: the modules that it is made of, with their versions |
| `codeq-service-linux-<arch>.spdx.json` | The bill of materials of the image |
| `codeq-<version>.tgz` | The Helm chart |
| `codeq.v1.yaml` | The HTTP API as an OpenAPI document: [how to read it](../api.md) |
| `SHA256SUMS.txt` | The SHA-256 checksums of all of these |
| `SHA256SUMS.txt.sigstore.json` | The signature of `SHA256SUMS.txt` |

The image is `ghcr.io/osvaldoandrade/codeq-service:<version>`, for
`linux/amd64` and `linux/arm64`. It holds the same server, byte for byte, as
`codeq-server-linux-<arch>`.

There is no key to download or to trust. A signature says which workflow of
which repository made it, on which tag, and it is in the public log of
[Sigstore](https://www.sigstore.dev). The release workflow runs the commands of
this page itself, before anything is published.

## The checksum

`install.sh` and the npm package do this by themselves, and install nothing
that does not match. By hand, next to the files that you downloaded:

```bash
sha256sum --ignore-missing --check SHA256SUMS.txt      # Linux
shasum -a 256 --ignore-missing --check SHA256SUMS.txt  # macOS
```

This says that a file arrived as it was published. Whoever can replace a file
can replace the list as well, so it does not say who published them. The next
two checks do.

## Who built it

With the [GitHub CLI](https://cli.github.com), which has to be logged in
(`gh auth login`):

```bash
version=0.8.0

gh attestation verify codeq-linux-amd64 \
  --repo osvaldoandrade/codeq \
  --signer-workflow osvaldoandrade/codeq/.github/workflows/release.yml \
  --source-ref "refs/tags/v$version"

gh attestation verify "oci://ghcr.io/osvaldoandrade/codeq-service:$version" \
  --repo osvaldoandrade/codeq \
  --signer-workflow osvaldoandrade/codeq/.github/workflows/release.yml \
  --source-ref "refs/tags/v$version"
```

The command succeeds only for a file, or an image, that the release workflow
has built for this tag. `--format json` prints all that is known about the
build, the commit among it.

The chart that Helm installs from the registry is the file of the release. To
check it, download it and give it to the first command, or compare its checksum:

```bash
helm pull oci://ghcr.io/osvaldoandrade/charts/codeq --version "$version"
gh attestation verify "codeq-$version.tgz" \
  --repo osvaldoandrade/codeq \
  --signer-workflow osvaldoandrade/codeq/.github/workflows/release.yml \
  --source-ref "refs/tags/v$version"
```

With [cosign](https://docs.sigstore.dev/cosign/) 3, which needs no account:

```bash
version=0.8.0
workflow=https://github.com/osvaldoandrade/codeq/.github/workflows/release.yml

cosign verify-blob SHA256SUMS.txt \
  --bundle SHA256SUMS.txt.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity "$workflow@refs/tags/v$version"

cosign verify "ghcr.io/osvaldoandrade/codeq-service:$version" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity "$workflow@refs/tags/v$version"
```

The first command checks the list, and the [checksum](#the-checksum) then
covers the files.

A tag of an image can be moved. The output of both tools has the digest of the
image that was checked; run the image by that digest
(`ghcr.io/osvaldoandrade/codeq-service@sha256:...`) to get that one and no
other.

If a check fails for a file of the release page, do not run it, and
[report it](../../SECURITY.md).

## What is in it

The bill of materials is attached to the release for reading, and most scanners
for known vulnerabilities take it as their input. It is signed too:

```bash
gh attestation verify codeq-server-linux-amd64 \
  --repo osvaldoandrade/codeq \
  --signer-workflow osvaldoandrade/codeq/.github/workflows/release.yml \
  --source-ref "refs/tags/v$version" \
  --predicate-type https://spdx.dev/Document/v2.3
```

The same works for the image.

## Building it again

The binaries depend on the source and on nothing else. You can build one on
your machine and compare:

```bash
git clone --branch "v$version" https://github.com/osvaldoandrade/codeq
cd codeq
scripts/release/build.sh "v$version" codeq-linux-amd64
shasum -a 256 dist/codeq-linux-amd64
```

The checksum is the one in `SHA256SUMS.txt`, whatever machine you build on. The
script takes bash, git and Go; Go fetches the version of itself that the tag
asks for.
