- `CHANGELOG.md` and `UPGRADING.md`. Each release lists what changed, what
  breaks and what the next release will change: before 1.0 an incompatible
  change is announced one release ahead
  ([#759](https://github.com/osvaldoandrade/codeq/issues/759)).
- The server logs a warning at startup for each group of configuration keys
  that the next release removes: `cluster.*`, `sharding.*`, `redisAddr` and
  `redisPassword`. It still starts with them.
- The GitHub release of a version shows its section of `CHANGELOG.md`. A
  release candidate (`vX.Y.Z-rc.N`) is published as a prerelease and does
  not become `latest`, neither as the tag of the server image nor as the
  version `npm install` resolves.
