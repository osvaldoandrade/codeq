# Security policy

## Reporting a vulnerability

Report it privately. Do not open an issue, a discussion or a pull request for
it: everybody can read those.

Open a report at
<https://github.com/osvaldoandrade/codeq/security/advisories/new>, or with
**Report a vulnerability** on the Security tab of the repository. Only you and
the maintainers can read it.

Say what you know of this:

- the version (`codeq version` for the command, `GET /version` for the server);
- how codeQ runs: as one node or as a Raft cluster, and what checks the tokens
  of its producers and workers;
- what somebody can do with the vulnerability, and what they need for it;
- the steps, or a program, that show it.

Leave out real tokens, keys and payloads.

## What happens then

1. You get an answer in the report within seven days: whether we can reproduce
   it, or what we still need to know.
2. The fix is written in private, in the same report. You can read it and try
   it out.
3. New versions carry the fix. The changelog lists it under "Security", and the
   report becomes a public advisory of this repository. It names you, unless
   you do not want that.

Please keep the vulnerability to yourself until the new versions are out.

## Versions that get fixes

The latest minor release and the one before it. A release candidate gets none:
its fixes come with the next candidate or with the final release.

For an older version, the fix is an upgrade.
[docs/upgrading.md](docs/upgrading.md) says how to do that without downtime.

## Checking what you run

The files and the image of a release are signed.
[docs/security/verifying-a-release.md](docs/security/verifying-a-release.md)
says how to check that what you have is what the release workflow has built.
