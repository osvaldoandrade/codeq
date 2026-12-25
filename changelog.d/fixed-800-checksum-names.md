- `SHA256SUMS.txt` of a release names the files as they are downloaded, so
  `shasum -a 256 -c SHA256SUMS.txt` works next to them. The names had the prefix
  `dist/`, and the check failed for everybody who tried it
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
