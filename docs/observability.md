# Observability

Every node serves its metrics at `GET /metrics` on the HTTP port, in the text
format of Prometheus and without a token. Scrape every node of a cluster: each one
knows only what happens on it.

## Series per command

The metrics about tasks have the label `command`. Clients make up commands, and
every series stays in the memory of the server and of Prometheus. So their number
is bounded. The first `metrics.maxSeries` commands that a server meets have series
of their own, and all others count together under the command `_other`, which no
task can have. After a restart the places are free again.

`codeq_metrics_folded_total{label="command"}` counts how often something went to
`_other`. When it grows, look at the commands. Often they contain something that is
different for every task, such as an ID, which belongs into the payload or the
metadata of the task.

| Setting | Environment | Default | Meaning |
|---|---|---|---|
| `metrics.maxSeries` | `METRICS_MAX_SERIES` | `2000` | How many commands have series of their own, from 1 to 1000000. |

Add the key `metrics` to the configuration file once every node runs v0.8.0 or
later: v0.7.x refuses a file with a key it does not know.
