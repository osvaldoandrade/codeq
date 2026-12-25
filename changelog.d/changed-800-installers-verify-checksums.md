- `install.sh` and the npm package check the binary against the `SHA256SUMS.txt`
  of its release, and refuse it when it does not match, when the list is missing
  or malformed, and when the download ends early. They print what did not match
  and install nothing. `install.sh` needs `sha256sum` or `shasum` for that
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- `install.sh` builds from source only when there is no release to install: the
  platform has no binary, `CODEQ_INSTALL_REF` is not a release tag, or the latest
  release is not known. It used to do so after a failed download as well. Set
  `CODEQ_INSTALL_MODE=source` to build in any case, which works for every branch
  and tag now ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- npm 12 runs the install script of a package only with your permission. Install
  the command with
  `npm install -g --allow-scripts=@osvaldoandrade/codeq @osvaldoandrade/codeq`;
  older versions of npm accept the option too
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
