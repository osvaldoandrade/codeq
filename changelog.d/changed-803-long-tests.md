- Every release, a release candidate too, has passed the long fault-injection tests on
  its own commit. Until now it had passed the CI, which gives them a short time. A
  release that could not wait for them, such as the fix of a security hole, says so in
  the message of its tag
  ([#803](https://github.com/osvaldoandrade/codeq/issues/803)).
- The tags of releases are annotated from this one on. In a clone,
  `git rev-parse v0.9.0` prints the name of the tag object, and
  `git rev-parse 'v0.9.0^{commit}'` that of the commit, which is the one that
  `GET /version` answers with
  ([#803](https://github.com/osvaldoandrade/codeq/issues/803)).
