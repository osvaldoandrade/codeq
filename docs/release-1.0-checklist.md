# Checklist for 1.0.0

1.0.0 is tagged when the seven exit criteria of the
[roadmap](roadmap-1.0.md#what-10-means) hold. This page says what shows that each of
them does, how it stands, and what is missing. The links to the runs, and what others
have to confirm, go into
[#803](https://github.com/osvaldoandrade/codeq/issues/803).

This is the state of v1.0.0-rc.1, on 29 December 2026. Go through the page with every
release candidate of 1.0.0 and bring it up to date.

| | Criterion | State |
|---|---|---|
| [1](#1-the-contract) | The contract is written and frozen | Met for the HTTP API, the streams and the Go packages. No job compares the settings, the values of the chart, the metrics and the commands with the last release |
| [2](#2-the-policy-of-a-topic) | Every policy field is enforced or refused | Met |
| [3](#3-tenants) | No route reads or changes the data of another tenant | Met |
| [4](#4-a-cluster-on-kubernetes) | A cluster is installed, upgraded, repaired and restored with the chart | Met |
| [5](#5-tls) | TLS is available on every listener | Met |
| [6](#6-the-main-consumer-on-a-candidate) | The main consumer runs on a candidate without its workarounds | Open. Cannot be shown here |
| [7](#7-faults) | No acknowledged task is lost | Met for the faults that are tested. The report of a candidate is the summary of its run of the long tests |
| | [Two weeks on a candidate](#two-weeks-on-a-candidate) without a change to a contract | Open. Cannot be shown here |

"Met" means that CI fails when it no longer holds. The jobs are those of
[`ci.yml`](../.github/workflows/ci.yml), and a release needs all of them green on its
own commit.

## 1. The contract

The HTTP API has its document,
[`api/openapi/codeq.v1.yaml`](../api/openapi/codeq.v1.yaml). In the job `test`,
`TestOpenAPIDescribesEveryRoute` fails for a route that it does not have,
`TestOpenAPIHasTheErrorCodes`, `TestOpenAPINamesTokensAndScopes` and
`TestOpenAPIHasTheFieldsOfTheTypes` hold it to the code, and every answer that the
end-to-end tests get is compared with it. The Go client and the command line are held to
it as well, by `TestEveryCall` and `TestTheTranscriptFitsTheAPI`.

The streams have the packages `codeq.worker.v1` and `codeq.producer.v1`
([streams](streams.md)).

[Compatibility](compatibility.md) is the policy: what every release of 1.x keeps, what a
minor release may add, and how something goes away. What v0.9.0 announced for v1.0.0 is
gone ([#799](https://github.com/osvaldoandrade/codeq/issues/799)), and
[UPGRADING.md](../UPGRADING.md) says what to do about each removal.

The job `build` compares with the last release. `make api-check` fails when something in
the document breaks a client and no entry of the changelog names it, `make proto-breaking`
when a message, a field or a name of the `.proto` files is gone or is another one, and
`make go-api-check` when a program that builds with the Go packages under `pkg/` would no
longer build. The last one has nothing to compare before v1.0.0 has its tag. In the job
`test`, `TestWhatIsDeprecatedIsAnnounced` fails for a name under `pkg/`, or a part of the
document, that is deprecated without a release and an entry of the changelog. So it fails
for whatever v1.0.0 itself would deprecate.

Missing: a job that compares the settings, the values of the Helm chart, the metrics and
the commands of `codeq` with the last release. `TestEveryMetricIsDocumented` holds the
metrics to their page, and `TestScriptsForV080GoOn` the commands to those of v0.8.0. For
the rest a reviewer has to see a name go.

## 2. The policy of a topic

The fields are in [the README](../README.md#queue-topic-administration). An unknown one
is answered `400`. In the job `test`, `TestTopicPolicyIsEnforcedE2E` shows the effect of
the attempts, the priorities, the retry, the retention and the dead-letter topic,
`TestCapOfThreeHoldsTheFourthClaim` and `TestThrottleSpacesOutDeliveries` that of the
dispatch limits, `TestKeyAtItsLimitHoldsBackOnlyItsTasks` and `TestOrderedQueueOverHTTP`
that of the concurrency keys, and
`TestAbsoluteExpiryHTTPRequiresDeadlineAndKeepsOriginalReceipt` that of an absolute
deadline. The queue of a subscription takes the same fields, and
`TestQueueOfASubscription` shows that it obeys them.

No test notices a new field that nothing applies. That is for the review of the change
that adds it.

## 3. Tenants

In the job `test`, `TestTenantIsolationConformance` calls every route of the server and
sends every message of both streams as another tenant, and then compares what the first
one sees with what it saw before. It fails for a route and for a message without such a
case, so whatever is added needs one. The rules are in
[the threat model](security/tenant-claim-threat-model.md#tenant-isolation-rules).

## 4. A cluster on Kubernetes

The job `helm-e2e` runs three nodes in a real Kubernetes cluster, with the commands that
it takes out of the documents.

| Step | Document | In `helm-e2e` | With faults and under load |
|---|---|---|---|
| Install | [Forming the cluster](../helm/codeq/README.md#forming-the-cluster) | `TestCluster` | |
| Upgrade | [Upgrades](../helm/codeq/README.md#upgrades), [Rolling upgrade](upgrading.md#rolling-upgrade-of-a-raft-cluster) | `TestUpgradeFromTheLastRelease`, from the chart and the image that it has published | the job `upgrade`, from the last release: `TestUpgrade_NodeByNodeThenTheRaise`, `TestUpgrade_RollBackBeforeTheRaise` |
| Replace a node | [A lost volume](../helm/codeq/README.md#a-lost-volume), [Replace a node](cluster-operations.md#replace-a-node) | `TestCluster` | the job `chaos`: `TestChaos_ReplaceMember`, `TestChaos_LoseDisk` |
| Restore | [From a single node to a cluster](../helm/codeq/README.md#from-a-single-node-to-a-cluster), [Restore](recovery.md#restore) | `TestASingleNodeBecomesACluster` | the job `chaos`: `TestChaos_RestoreBackup` |

## 5. TLS

There are four listeners: the HTTP API, the two streams and Raft
([transport security](security/transport.md)). In the job `test`,
`TestWhichClientsAListenerLetsIn` connects to the first three with TLS, and
`TestNothingButTLSIsOnTheWire` and `TestARunningClusterMovesFromPlaintextToStrictTLS`
show the same for Raft. In the job `helm-e2e`, `TestClusterWithTLS` installs a cluster
with it, and `TestClusterMovesToTLS` moves one that runs.

Raft does not start in plaintext on an address that other machines can reach, unless
the configuration says that this is meant (`TestPlaintextRaftOffLoopbackStopsTheStart`),
and the chart installs no such cluster (`TestTheChartRefusesAClusterInPlaintext`).

The profiles stay plaintext. They are off, and on loopback, unless somebody
[changes that](security/transport.md#what-stays-plaintext).

## 6. The main consumer on a candidate

No test of this repository can stand in for this. The main consumer talks to codeQ with
an HTTP driver of its own today, and carries the workarounds that
[#803](https://github.com/osvaldoandrade/codeq/issues/803) lists. What it needs from
here is there: the [Go clients](../README.md#go-sdk) came with v0.9.0.

Its maintainers confirm in #803, with links, that all of this holds for one
installation:

- `GET /version` answers with the `version` and the `commit` of the candidate on every
  node.
- Its `go.mod` has codeQ at the version of the candidate. It creates tasks with
  `pkg/producerclient` and works on them with `pkg/workerclient`, and the driver of its
  own is gone.
- The tokens of its workers name the commands that they may claim, in `eventTypes`. codeQ
  asks for that since v0.7.0 ([scopes](security/scopes.md#working-on-tasks)).
- None of the workarounds is left. One that has to stay shows that codeQ still lacks
  something: that gets an issue, and the criterion stays open.

## 7. Faults

The job `chaos` runs [the scenarios](resilience.md#scenarios) with short times on every
change, and a release needs a green run of [the long tests](../CONTRIBUTING.md#the-long-tests)
on its own commit; 1.0.0 and its candidates are never the urgent release that goes on
without them. When that run failed at first and was repeated, #803 also says why it had
failed. Only the long tests have the steps of the clock (`TestChaos_ClockSteps`) and two
hours of faults picked at random (`TestChaos_Soak`). After each scenario that passes, the
harness damages a copy of what it recorded, and fails when the checker does not notice.

A scenario that breaks only a rule with a known issue is skipped, and its run is green all
the same. So look at the list `knownIssues` in
[`scenario_test.go`](../internal/chaos/scenario_test.go) as well: it has to be empty for
1.0.0, and it is. The one entry that it had after v0.9.0, a repeated publish that did
not know the tasks of deleted subscriptions
([#1005](https://github.com/osvaldoandrade/codeq/issues/1005)), went with the repair.

A few faults are not tested, such as a slow disk and clocks that differ between the nodes.
The list is in [Not covered](resilience.md#not-covered).

The report of a candidate is the summary of the run of the long tests on its commit: a
table with every scenario, its seed, what it did and how it ended.
[#803](https://github.com/osvaldoandrade/codeq/issues/803) has the link for each
candidate, and [the page about resilience](resilience.md#report-of-a-run) has such a
report in full.

## Two weeks on a candidate

#803 asks for this besides the seven criteria. No test can stand in for it either: it
takes the installation of [criterion 6](#6-the-main-consumer-on-a-candidate) and its
work.

- The two weeks begin when the last node of that installation runs the candidate. What
  shows them is `GET /version` of every node at the beginning and at the end, with the
  same `version` and `commit`.
- Every new candidate starts them again, also one that only repairs something: 1.0.0 is
  made from the one that ran.
- A candidate that changes a contract opens [criterion 1](#1-the-contract) again as well.

[ADR 0017](adr/0017-v1-contract.md) says what the contracts are. This lists the files in
which one can have changed since the candidate before:

```bash
git diff --stat v1.0.0-rc.1 v1.0.0-rc.2 -- api pkg internal/observability/metrics \
  internal/storage/datadir internal/core/clusterversion/features.go
```

| Contract | Where |
|---|---|
| The HTTP API | `api/openapi/codeq.v1.yaml` |
| The gRPC API | the `.proto` files below `pkg/api` |
| The Go packages | what `pkg/producerclient`, `pkg/workerclient`, `pkg/adminclient` ([#795](https://github.com/osvaldoandrade/codeq/issues/795)), `pkg/domain`, `pkg/auth` and `pkg/api` export |
| Configuration keys and variables | `pkg/config` |
| Metric names and labels | `internal/observability/metrics` |
| The format on disk and the upgrade path | `internal/storage/datadir`, and the features in `internal/core/clusterversion/features.go` |

When it lists nothing, no contract has changed. For a file that it lists, read the
difference: a comment is no change, and a new field is one.

## Tag 1.0.0

1. Everything above is met, and #803 has the links.
2. Start from the commit of the last candidate, on the branch `release/1.0` when `main`
   has gone on since. Make the section of 1.0.0 out of those of its candidates, and close
   the cluster version, as
   [for every release](../CONTRIBUTING.md#cutting-a-release).
3. Nothing else may differ from the candidate. This has to print nothing:

   ```bash
   git diff --stat v1.0.0-rc.2 HEAD -- . ':!CHANGELOG.md' ':!UPGRADING.md' ':!changelog.d' \
     ':!helm/codeq/Chart.yaml' ':!internal/core/clusterversion/features_test.go'
   ```
4. The new commit needs green long tests and a green CI of its own, as every release
   does. Then cut it.
