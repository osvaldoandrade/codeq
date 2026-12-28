#!/usr/bin/env bash
# api-check.sh
#
# Compares the OpenAPI document with the one of the last release, and fails when
# something breaks clients that the changelog does not announce. "make api-check"
# installs the oasdiff that it needs.
set -euo pipefail

cd "$(dirname "$0")/.."
document=api/openapi/codeq.v1.yaml
work=bin/api

release="$(scripts/release/previous.sh)"
mkdir -p "$work"
git show "$release:$document" >"$work/$release.yaml"
oasdiff changelog --format json "$work/$release.yaml" "$document" >"$work/changes.json"
go run ./internal/tools/changelog api "$release" --report "$work/changes.json"
