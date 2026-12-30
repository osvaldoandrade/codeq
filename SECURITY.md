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

## Checking what you run

The files and the image of a release are signed.
[docs/security/verifying-a-release.md](docs/security/verifying-a-release.md)
says how to check that what you have is what the release workflow has built.
