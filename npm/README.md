# @osvaldoandrade/codeq (npm)

This package installs the `codeq` native binary from GitHub Releases and
puts it on your PATH via npm. The npm wrapper is the recommended entry
point for users who already have a Node.js toolchain — the heavy lifting
(server runtime, gRPC streams, Pebble persistence) all happens in the
single Go binary it downloads.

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

- **Runs the server** (`codeq server` / `codeq run`) — HTTP + gRPC on
  embedded Pebble, no external broker required. See
  [_STYLE.md § Value proposition](../docs/_STYLE.md#1-value-proposition).
- **Scaffolds deployments** (`codeq install --target docker|kubernetes`)
  — generates a Docker Compose stack with the pre-built `codeq` image or
  a Helm-ready Kubernetes bundle.
- **Drives the API** (`codeq tasks ...`, `codeq queues ...`,
  `codeq cluster ...`) — administrative operations against a running
  server.

Full command surface: [docs/15-cli-reference.md](../docs/15-cli-reference.md).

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

This generates a `codeq-install/` directory with a Compose stack that
points at a pre-built `osvaldoandrade/codeq` image. Editing the Go
source in this repo does **not** change that image — you need to
rebuild and republish, or point Compose at a locally-built tag. The
generated stack is the fastest path from `npm i -g` to a running
server.

For Kubernetes:

```bash
codeq install --target kubernetes --size medium --no-prompt
```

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

- [Root README](../README.md) — project overview and quickstart.
- [Getting started](../docs/00-getting-started.md) — first task, end to end.
- [CLI reference](../docs/15-cli-reference.md) — every subcommand and flag.
- [_STYLE.md § Value proposition](../docs/_STYLE.md#1-value-proposition) — what codeq is in one paragraph.
