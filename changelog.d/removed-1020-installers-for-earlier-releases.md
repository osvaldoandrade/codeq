- `install.sh` and the npm package read the `SHA256SUMS.txt` of a release in one form,
  `<checksum>  <name>`. The form of the releases up to v0.6.0, with `dist/` before the
  name, is malformed now, so these two no longer install such a release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
