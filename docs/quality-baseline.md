# Quality regression baseline

First measured on 2026-07-20 at `3d91502`; the lint and coverage sections
were re-measured on 2026-12-14 with Go 1.26.12. This file is an inventory
and a ratchet, not a claim that the remaining debt is acceptable.

## Lint

Measured on 2026-12-14 with golangci-lint v2.12.2. The July baseline was
1,264 findings; the inventory is now 302.

| Category | Count | Disposition |
| --- | ---: | --- |
| revive (missing doc comments) | 133 | internal exported identifiers; document by touched package |
| goconst | 77 | repeated literals in production code; fix by touched package |
| gocognit/gocyclo/cyclop/nestif/funlen | 85 | complexity debt; refactor with behavior tests |
| dupl | 7 | inspect individually |
| everything else | 0 | enforced on every line by `make lint-zero` |

Three gates apply:

- **`make lint-zero`** runs the linters that have no finding anywhere
  (`ZERO_LINTERS` in the Makefile: bodyclose, errcheck, errorlint,
  exhaustive, gocritic, govet, ineffassign, intrange, nilerr, perfsprint,
  staticcheck, unparam, unused and the rest of that list) against all code.
  A clean category cannot regress. When a category above reaches zero, the
  same PR adds its linter to `ZERO_LINTERS`.
- **`make lint`** (required) runs `lint-zero` and then rejects any finding
  introduced after the PR base, for every enabled linter.
- **`make lint-audit`** (warn-only) prints the whole inventory.

69 of the 302 findings sit in files that were moved verbatim by the package
restructuring (the CLI, the split task repository, the config loader).
`.golangci.yml` excludes exactly those files from the complexity, duplication
and documentation linters so the moves did not fail the delta gate; each path
is deleted from the exclusion when its package is clean.

Policy decisions recorded here because they change the counts: `goconst`,
`unparam` and `prealloc` do not apply to `_test.go` files, a `switch` with a
`default` branch counts as exhaustive, and the deprecated `pkg/persistence`
packages are exempt from `revive`. The `modernize` linter is not enabled
because it panics on this code base in v2.12.2.

The required race suite runs with `-short`; performance scenarios are behind
the `bench` build tag and run in the benchmark workflow.

## Coverage

Measured on 2026-12-14, the gate profile (`make test`) is 68.9% (8,000 of
11,612 statements); the CLI, previously excluded as a `main` package, is now
counted. The required total floor is 68%. Per-file floors apply to
the stable layers listed under `override` in `.testcoverage.yml`
(`internal/core`, `internal/server/http`, the auth packages, the clients and
the small pure helpers). The lowest packages are `pkg/domain` (21%),
`internal/cluster` (44%) and `internal/server/grpc/worker` (44%); #654 owns raising them.

## Gosec

Gosec v2.28.0 at medium confidence and severity reports 71 findings:

| Rule | Count | Disposition |
| --- | ---: | --- |
| G115 integer conversion | 54 | bound is established by modulo, protobuf/domain limits, timestamps, or length checks; add narrowly scoped rationale or fix |
| G108 optional pprof | 1 | keep opt-in listener separate and loopback by default; scoped suppression |
| G404 non-cryptographic random | 3 | scheduling jitter only, never identity/token/key material; scoped suppression |
| G301 directory permission | 6 | fix to owner/group or owner-only permissions |
| G304 operator-selected file | 5 | validate containment where data is written; document same-user CLI/config reads |
| G204 subprocess arguments | 1 | fixed executable vectors produced by the installer; scoped suppression |
| G306 file permission | 1 | fix secret-bearing output to owner-only permissions |

That initial inventory is now reduced to zero unsuppressed medium/high
findings. The remaining accepted cases are source-local suppressions whose
rule IDs and rationales are validated by the required job.

The required security job rejects every unsuppressed medium/high-severity
finding, tracks suppressions, and rejects suppression comments without both a
rule ID and rationale. Govulncheck is required independently.

## Gate policy

- A suppression names exactly one rule and states the established bound or why
  the operation is non-security-sensitive.
- Generated protobuf files and test-only benchmark code do not define the
  production baseline.
- The base SHA, tool version, and full-audit counts are updated only in a PR
  that includes the generated reports and explains every count change.
- No green delta gate may be described as a clean repository-wide audit.
- The separate legacy coverage subset is required at its measured 62.1% floor;
  the canonical full-suite gate remains the 48% total policy.

This evidence authorizes no release, deployment, GCP, Kubernetes, workload, or
production access.
