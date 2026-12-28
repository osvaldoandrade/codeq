- A release has the server as a binary too: `codeq-server-<os>-<arch>` for Linux
  and macOS, each for amd64 and arm64
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- You can check who built what you run. The files and the image of a release have
  provenance and a bill of materials (SPDX), and `SHA256SUMS.txt` and the image
  are signed with cosign. There is no key to install: the signature names the
  release workflow and the tag. `docs/security/verifying-a-release.md` has the
  commands for `gh` and for cosign
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- The same commit gives the same binaries on every machine. To compare one with
  that of a release, build it with `scripts/release/build.sh`
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
