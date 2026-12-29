# @osvaldoandrade/codeq (npm)

This package installs `codeq`, the command line tool of
[codeQ](https://github.com/osvaldoandrade/codeq), a durable task queue
server. It downloads the binary of the tool from GitHub Releases and puts
it on your PATH via npm. The server is not part of it: that is the image
`ghcr.io/osvaldoandrade/codeq-service`, which the tool can set up for you.

The version field in `package.json` is `0.0.0-development`; the actual
released version comes from the GitHub Releases tag. The postinstall
script downloads `codeq-<os>-<arch>` from
`https://github.com/osvaldoandrade/codeq/releases/download/v<version>/`
and writes it to `native/codeq` in the package.

Before it does so, it checks the binary against the `SHA256SUMS.txt` of the
same release. When the checksum is another one, when the file is not in the
list, and when the list is missing or malformed, the script prints what did
not match and npm fails the installation.

## What you get

The `codeq` CLI is a single Go binary that:

- **Sets up a server** (`codeq install --target docker|kubernetes`) — writes
  a Docker Compose stack with the pre-built image, or the values for the
  Helm chart.
- **Talks to a running server** — `codeq task` creates tasks and shows what
  became of them, `codeq queue` and `codeq dlq` show what waits, `codeq topic`,
  `codeq schedule` and `codeq apply` keep the rules, and `codeq cluster` and
  `codeq admin backup` are for whoever runs the servers. `codeq worker start`
  claims tasks, to try a queue out.
- **Keeps your settings** (`codeq init`, `codeq auth`) — the address of the
  server and the tokens.

`codeq --help` lists the commands, and `codeq <command> --help` their flags.
[The command line](https://github.com/osvaldoandrade/codeq/blob/main/docs/cli.md)
has all of them on one page.

## Install

```bash
npm install -g --allow-scripts=@osvaldoandrade/codeq @osvaldoandrade/codeq
codeq --help
```

Node.js 18 or newer is required (`engines.node: ">=18"`).

npm 12 and newer run the install script of a package only when you allow it,
which is what `--allow-scripts` does. Without it the package is installed and
the binary is missing. Older versions of npm run the script with or without
the flag.

## Quick start (Docker Compose stack)

```bash
codeq install --target docker --size dev --no-prompt
cd codeq-install
docker compose up -d
```

This generates a `codeq-install/` directory with a Compose stack that runs
the pre-built image `ghcr.io/osvaldoandrade/codeq-service`. `CODEQ_IMAGE` in
its `.env` names the image, if you want to run one of your own. The server
listens on `http://localhost:8080`, takes the gRPC streams of workers on port 9091
and those of producers on 9092, and accepts the token `dev-token`. The three ports
are in `.env` too.

For Kubernetes:

```bash
codeq install --target kubernetes --size medium --no-prompt
```

This writes the values for the Helm chart of the release and the `helm` command
that installs it: a Raft cluster of three nodes for `medium`, a single node for
`dev` and `small`.

## Upgrade

```bash
npm install -g --allow-scripts=@osvaldoandrade/codeq @osvaldoandrade/codeq@latest
```

## Environment overrides

- `CODEQ_GITHUB_REPO` (default `osvaldoandrade/codeq`) — download
  binaries from another repo or fork.
- `CODEQ_RELEASE_TAG` (default `v<packageVersion>`) — pin to a specific
  tag instead of the version in `package.json`.
- `CODEQ_GITHUB_TOKEN` — required for private-repo releases; also picks
  up `GITHUB_TOKEN` if set.

## Troubleshooting

If your platform is not in the supported matrix (`linux`, `darwin` and
`windows`, each for `amd64` and `arm64`), postinstall exits non-zero and
prints a source-install fallback, which needs `git` and `go`:

```bash
curl -fsSL https://raw.githubusercontent.com/osvaldoandrade/codeq/main/install.sh | sh
```

If `codeq` says that its native binary was not found, npm did not run the
install script. Install the package again with `--allow-scripts` as above.

## See also

- [README of codeQ](https://github.com/osvaldoandrade/codeq/blob/main/README.md) — what
  it is, the quick start and the HTTP API by example.
