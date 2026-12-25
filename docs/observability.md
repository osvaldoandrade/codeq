# Observability

Every node serves its metrics at `GET /metrics` on the HTTP port, in the text
format of Prometheus and without a token. Scrape every node of a cluster: each one
knows only what happens on it.

## How long tasks wait and run

| Metric | What it tells |
|---|---|
| `codeq_task_wait_seconds{command}` | How long a task was ready before a worker claimed it |
| `codeq_task_run_seconds{command}` | The time from the claim to the result or the nack of the worker |
| `codeq_task_processing_latency_seconds{command,status}` | The time from the create to the end of the task, with every delay and every attempt |

The first two describe deliveries: a task that is delivered three times counts
three times. All three are histograms. This is the time within which 95% of the
tasks of each command were claimed:

```
histogram_quantile(0.95, sum by (command, le) (rate(codeq_task_wait_seconds_bucket[5m])))
```

- The wait begins when a worker could have the task: when it is created, when it
  comes back from a worker or from the dead-letter queue, or when its delay is
  over. A pause and a [dispatch limit](dispatch-limits.md) make it longer.
- When the wait grows, the workers do not keep up. Compare it with the run: either
  each task takes longer than before, or there are more of them.
- A delivery without an answer is not in the run, because nobody knows when the
  worker gave up. `codeq_lease_expired_total` counts those. A task that a worker
  deferred or abandoned is not in it either: it did not run.

## Series per command

The metrics about tasks have the label `command`. Clients make up commands, each of
them takes about 80 series, most of them buckets of histograms, and a series stays
in the memory of the server and of Prometheus. So the number of commands is bounded.
The first `metrics.maxSeries` commands that a server meets have series of their own,
and all others count together under the command `_other`, which no task can have.
After a restart the places are free again.

`codeq_metrics_folded_total{label="command"}` counts how often something went to
`_other`. When it grows, look at the commands. Often they contain something that is
different for every task, such as an ID, which belongs into the payload or the
metadata of the task.

| Setting | Environment | Default | Meaning |
|---|---|---|---|
| `metrics.maxSeries` | `METRICS_MAX_SERIES` | `2000` | How many commands have series of their own, from 1 to 1000000. |

Add the key `metrics` to the configuration file once every node runs v0.8.0 or
later: v0.7.x refuses a file with a key it does not know.

## Access log

With `accessLog: true` (`ACCESS_LOG`) a node writes a line to its log for every
HTTP request, when the answer is complete. It is off by default. The lines are at
the level `INFO` and are written whatever `logLevel` is. For the key `accessLog` in
the configuration file the same holds as for `metrics`: every node has to run v0.8.0
or later.

```json
{"time":"2026-12-25T18:40:03.512Z","level":"INFO","msg":"request","event":"codeq_request","method":"POST","route":"/v1/codeq/tasks/:id/result","status":200,"durationMs":1.734,"tenantId":"acme","requestId":"4f1c2a9d5b7e4c0f8a3d6e1b2c9f7a50"}
```

| Field | Meaning |
|---|---|
| `route` | The pattern of the route, never the path itself. `unmatched` is a request for which there is no route. |
| `status` | The status of the answer, or 499 when the client left before there was one. |
| `durationMs` | How long the answer took. A claim that waits for a task takes as long as it waits. |
| `tenantId` | The tenant of the token. It is empty when the request had none that the server accepts. |
| `requestId` | The `X-Request-Id` of the request, cut after 128 characters, or the one that the server gave it. The answer has it too. |

Nothing else of a request is in the line: no token, no header, no query, no task ID
and no payload. A follower that sends a request on to the leader writes a line, and
the leader writes one with the same `requestId`.

Requests for `/metrics` and the health checks are in the log like all others. The
messages on the gRPC streams of workers and producers are not.
