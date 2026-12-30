# The command line

`codeq` creates tasks, looks into queues and changes what an installation has, from a
terminal or from a script. It uses the [HTTP API](api.md), and the token decides what it
may do there. [Install it](../README.md#install-the-cli), and tell it which server it
talks to. It asks for the token then:

```bash
codeq init --base-url https://codeq.example.com
codeq task create --event render_video --payload '{"jobId":500}'
codeq queue list
```

- [Settings](#settings) and the profiles that keep them
- [Output](#output) for people and for programs
- [When a command fails](#when-a-command-fails)
- [Commands that delete](#commands-that-delete)
- [Topics and schedules in a file](#topics-and-schedules-in-a-file)
- [Completion](#completion) in the shell
- [Versions](#versions)
- [Commands](#commands), with their flags
- [Requests and scopes](#requests-and-scopes) of each command

## Settings

A setting comes from its flag, from its variable, or from the active profile, in this
order.

| Flag | Variable | What it is |
|---|---|---|
| `--base-url` | `CODEQ_BASE_URL` | The URL of the server, `http://localhost:8080` when nothing says otherwise. For a cluster it can be the URLs of several nodes, with commas between them |
| `--producer-token` | `CODEQ_PRODUCER_TOKEN` | The token of every command but `codeq worker start` |
| `--worker-token` | `CODEQ_WORKER_TOKEN` | The token of `codeq worker start`, which uses the other one when there is none |
| `--profile` | `CODEQ_PROFILE` | The profile to use in the place of the active one |

[Transport security](security/transport.md#clients) has the flags for certificates, and
[Commands](#commands) all of them.

The profiles are in `~/.codeq/config.yaml`, which nobody but its owner can read.
`CODEQ_CONFIG_DIR` names another directory. `codeq init` makes a profile. `codeq auth
login` gets a token from an identity service for it, and `codeq auth set` takes one that
you have. The profile that one of the three has changed last is the active one:

```bash
codeq init --profile staging --base-url https://staging.example.com
codeq init --profile production --base-url https://codeq.example.com
codeq queue list --profile staging
```

A script needs no profile. The variables also keep the token off the command line, which
other users of the machine can see:

```bash
export CODEQ_BASE_URL=https://codeq.example.com
export CODEQ_PRODUCER_TOKEN="$TOKEN"
codeq queue stats render_video -o json
```

## Output

A command prints a table, or one line that says what it has done:

```text
$ codeq queue list
QUEUE         READY  DELAYED  IN PROGRESS  DLQ  PAUSED
render_video  112    3        20           1    -
send_mail     0      0        0            0    2026-12-25T10:00:00Z
```

With `-o json` it prints the answer of the server byte for byte, and with `-o yaml` the
same as YAML. `codeq task get` and `codeq task result` print JSON without the flag. Take
one of these two for a script, because a table can get another column.

A list has all entries, however many pages the server makes of them. With `--limit` it
has fewer, and says which `--cursor` goes on after them. In JSON that is `nextCursor`, and
the pages are one document:

```bash
codeq dlq list render_video -o json | jq -r '.tasks[].id'
```

What a command has found or done goes to the standard output. Errors, warnings and
questions go to the standard error.

The node of a cluster that answers can be a moment behind the leader. Right after a change
a command can still show what was there before it, or find nothing yet.

## When a command fails

The exit status is 0 when the command has done what it says, and 1 when it has not. The
error has the [code](errors.md#codes) and the message of the server, the HTTP status, and
the ID of the request, which the log of the server has as well. When there is something
to do about it, another line says what:

```text
$ codeq queue stats render_video
[ERROR] forbidden: the token lacks the scope codeq:queues:read (HTTP 403, request r-1)
Ask whoever issues the token for one that allows this. codeq auth whoami shows what the token has.
```

What passes by itself needs no loop around the command. While no node leads the cluster
it asks again, for up to 30 seconds, or 90 when it is about many tasks. A change of the
members goes on for as long as its `--timeout` says.

`outcome_unknown` is the code when the answer to a change got lost, because a connection
broke or the server took too long. The change is made, or it is not. The line below the
error says how to find out, or that running the command again does no harm.

## Commands that delete

`codeq queue purge`, `codeq task cleanup` and the commands with the name `delete` say what
will be gone, and ask:

```text
$ codeq queue purge render_video --state dlq
This deletes the dlq tasks of the queue render_video (1), with their results. Go on? (y/N)
```

`--yes` is the answer in advance. Without it, a command that nobody can answer, such as
one in a script, deletes nothing and fails.

## Topics and schedules in a file

[`codeq apply`](#codeq-apply) creates the topics, their subscriptions and the schedules
that a file describes, or changes them to what it says. The file can be with the code of
the workers then, and every release can apply it, because running it again changes
nothing:

```text
$ codeq apply -f queues.yaml
[OK] Topic orders created, version 1
[OK] Subscription billing of the topic orders changed, version 2
[OK] Schedule nightly unchanged, version 7
```

What you take out of the file stays on the server until you delete it there.

## Completion

`codeq completion` prints a script with which the shell completes the commands, their
flags, and the values of those that take only a few. This line in the file that the shell
reads when it starts turns it on:

| Shell | File | Line |
|---|---|---|
| Bash, with the package `bash-completion` | `~/.bashrc` | `source <(codeq completion bash)` |
| Zsh, below `compinit` | `~/.zshrc` | `source <(codeq completion zsh)` |
| fish | `~/.config/fish/config.fish` | `codeq completion fish \| source` |
| PowerShell | the one that `$PROFILE` names | `codeq completion powershell \| Out-String \| Invoke-Expression` |

## Versions

`codeq version` prints the release of the command line, and `codeq version --server` the
one of the server.

<!-- What follows is made from the help of the commands. Change that, and run
     go test ./internal/cli -run TestTheManual -update -->

## Commands

| Command | What it does |
|---|---|
| [`codeq admin backup`](#codeq-admin-backup) | Take a backup of a running cluster, or check one |
| [`codeq apply`](#codeq-apply) | Create or change the topics, subscriptions and schedules in a file |
| [`codeq audit list`](#codeq-audit-list) | List what administrators have changed, the newest first |
| [`codeq auth clear`](#codeq-auth-clear) | Remove the tokens from the profile |
| [`codeq auth login`](#codeq-auth-login) | Get a token from an identity service and keep it in the profile |
| [`codeq auth set`](#codeq-auth-set) | Keep a token in the profile |
| [`codeq auth show`](#codeq-auth-show) | Show the profile, with a part of each secret only |
| [`codeq auth whoami`](#codeq-auth-whoami) | Show what the server reads in the token: tenant, scopes and end |
| [`codeq callback list`](#codeq-callback-list) | List the callbacks that have failed, or the ones that are still tried |
| [`codeq callback redeliver`](#codeq-callback-redeliver) | Send a callback that has failed once more |
| [`codeq cluster add`](#codeq-cluster-add) | Make a node a member of every shard group |
| [`codeq cluster members`](#codeq-cluster-members) | List the members of every shard group |
| [`codeq cluster remove`](#codeq-cluster-remove) | Take a node out of every shard group |
| [`codeq cluster status`](#codeq-cluster-status) | Show which node leads each shard |
| [`codeq cluster transfer`](#codeq-cluster-transfer) | Hand the leadership of every shard group to one member |
| [`codeq dlq list`](#codeq-dlq-list) | List the dead-lettered tasks of a queue, with their errors |
| [`codeq dlq requeue`](#codeq-dlq-requeue) | Give the dead-lettered tasks of a queue their attempts again |
| [`codeq init`](#codeq-init) | Keep the address of a server and its tokens in a profile |
| [`codeq install`](#codeq-install) | Write the files to run a server with Docker or Kubernetes |
| [`codeq queue inspect`](#codeq-queue-inspect) | Show how many tasks a queue has, on one line |
| [`codeq queue list`](#codeq-queue-list) | List the queues, with how many tasks they have |
| [`codeq queue pause`](#codeq-queue-pause) | Stop the deliveries of a queue |
| [`codeq queue purge`](#codeq-queue-purge) | Delete the tasks that wait in a queue |
| [`codeq queue resume`](#codeq-queue-resume) | End the pause of a queue |
| [`codeq queue stats`](#codeq-queue-stats) | Show how many tasks a queue has, and what holds them back |
| [`codeq schedule apply`](#codeq-schedule-apply) | Create a schedule, or replace its rule |
| [`codeq schedule delete`](#codeq-schedule-delete) | Delete a schedule |
| [`codeq schedule get`](#codeq-schedule-get) | Show a schedule, with its last runs |
| [`codeq schedule list`](#codeq-schedule-list) | List the schedules, with the time of their next task |
| [`codeq schedule pause`](#codeq-schedule-pause) | Stop a schedule, and keep it |
| [`codeq schedule resume`](#codeq-schedule-resume) | Let a paused schedule go on, from now |
| [`codeq schedule run`](#codeq-schedule-run) | Create a task of a schedule now |
| [`codeq task cancel`](#codeq-task-cancel) | Withdraw a task that has not finished |
| [`codeq task cleanup`](#codeq-task-cleanup) | Delete the finished tasks whose retention has ended |
| [`codeq task create`](#codeq-task-create) | Create a task |
| [`codeq task delete`](#codeq-task-delete) | Delete a task and its result |
| [`codeq task get`](#codeq-task-get) | Show a task, with its last attempts |
| [`codeq task list`](#codeq-task-list) | List the tasks of a queue that are in one state |
| [`codeq task requeue`](#codeq-task-requeue) | Give a dead-lettered task all of its attempts again |
| [`codeq task result`](#codeq-task-result) | Show the result of a task that has finished |
| [`codeq topic apply`](#codeq-topic-apply) | Create a topic, or replace its policy |
| [`codeq topic delete`](#codeq-topic-delete) | Delete a topic |
| [`codeq topic get`](#codeq-topic-get) | Show a topic, with its policy |
| [`codeq topic list`](#codeq-topic-list) | List the topics |
| [`codeq topic publish`](#codeq-topic-publish) | Give a message to the subscriptions of a topic |
| [`codeq topic subscription apply`](#codeq-topic-subscription-apply) | Create a subscription, or replace its policy and its filter |
| [`codeq topic subscription delete`](#codeq-topic-subscription-delete) | Delete a subscription |
| [`codeq topic subscription get`](#codeq-topic-subscription-get) | Show a subscription, with its policy and its filter |
| [`codeq topic subscription list`](#codeq-topic-subscription-list) | List the subscriptions of a topic |
| [`codeq version`](#codeq-version) | Print the version of this command line, or that of the server |
| [`codeq worker start`](#codeq-worker-start) | Claim tasks and print them, to try a queue out |

Each of them takes these flags as well:

```text
      --admin                   Send X-Role: ADMIN, which only a server with devAllowRoleHeader looks at (or CODEQ_ADMIN) (default true)
      --base-url string         URL of the server (or CODEQ_BASE_URL) (default "http://localhost:8080")
      --ca-cert string          PEM file with the CAs to trust, instead of the ones of the system (or CODEQ_CA_CERT)
      --client-cert string      PEM file with the certificate for a server that asks for one (or CODEQ_CLIENT_CERT)
      --client-key string       PEM file with the key of --client-cert (or CODEQ_CLIENT_KEY)
      --iam-api-key string      API key for the identity service (or CODEQ_IAM_API_KEY)
      --iam-base-url string     URL of the identity service, for codeq auth login (or CODEQ_IAM_BASE_URL)
      --insecure                Do not check the certificate of the server; whoever answers receives the token (or CODEQ_INSECURE)
      --producer-token string   Token of a producer or an administrator (or CODEQ_PRODUCER_TOKEN) (default "producer-token")
      --profile string          Profile to take the settings from (or CODEQ_PROFILE)
      --worker-token string     Token of a worker, a JWT (or CODEQ_WORKER_TOKEN)
```

### codeq admin backup

Takes a backup of everything the cluster stores while it serves tasks, and checks it.

The token needs the scope `codeq:operator`, and every member takes the request. One node has to lead every
shard. The nodes see to that some seconds after an election, and `codeq cluster transfer` does it at once.

The backup holds every payload and result, the URLs of the webhooks with the credentials in them, and the
record of who changed what, and it is not encrypted. The file is created for its owner alone. Protect it, and
every copy of it, as you protect the data directory.

`codeq-server restore` makes a new cluster from a backup, see [docs/recovery.md](recovery.md).

```bash
codeq admin backup -o codeq.tar
codeq admin backup -o - | gpg --encrypt --recipient ops@example.com > codeq.tar.gpg
codeq admin backup --verify codeq.tar
```

```text
codeq admin backup [flags]

      --force           Replace the file if there is one
  -o, --output string   File to write the backup to, or - for the standard output
      --verify string   Take no backup and check this one, without a server
```

### codeq apply

Creates the topics, the subscriptions and the schedules in a file, or changes them to what it says. Each document
of the file, in YAML or JSON, has one of them:

```text
kind: Topic
name: orders
spec: {priorityTiers: [0, 5], maxAttempts: 3}
---
kind: Subscription
topic: orders
name: billing
spec: {priorityTiers: [0], maxAttempts: 3, filter: {metadata: {region: eu}}}
---
kind: Schedule
name: nightly
spec: {cron: 0 3 * * *, timezone: America/Sao_Paulo, command: SYNC, payload: {full: true}}
```

A spec has the fields of the API, and it is the whole of it: what it leaves out goes back to its default. The
command reads all documents and asks the server for what is there before it changes anything. Then it goes through
them in their order, and stops at the first that the server refuses. It deletes nothing, and running it again
does no harm.

```bash
codeq apply -f queues.yaml
```

```text
codeq apply [flags]

  -f, --file string     File with the documents, or - for the standard input (required)
  -o, --output format   json, yaml or table (default a line for each)
```

### codeq audit list

Lists the actions of administrators that changed something or were refused, the newest first. [docs/audit.md](audit.md) of the
server names the actions.

```bash
codeq audit list --action queue.purge --limit 20
```

```text
codeq audit list [flags]

      --action string   Only this action, such as topic.upsert
      --actor string    Only the actions of this subject
      --all-tenants     The actions in every tenant. Needs the scope codeq:operator
      --cursor string   Go on where a list with a limit has ended
      --limit int       Print that many records at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
      --since time      Only actions at or after this time, as 2030-01-31T08:00:00Z
      --target string   Only the actions on this topic, schedule, queue, task or node
      --until time      Only actions before this time
```

### codeq auth clear

Remove the tokens from the profile.

```bash
codeq auth clear --worker
```

```text
codeq auth clear [flags]

      --all        Both, which is the default
      --producer   Only the token of the producer
      --worker     Only the token of the worker
```

### codeq auth login

Logs in at an identity service with an email address and a password, exchanges the token that it returns
for one of codeQ, and keeps that in the profile. Asks for what is missing.

The address of the service comes from `--iam-base-url`, `CODEQ_IAM_BASE_URL` or the profile. The login goes to its
route signInWithPassword and the exchange to token/exchange, with the API key of the service in the header
X-API-Key and with no query.

The other flags are for a service with other routes. The URL, the value of a header and the body of the login
can have `{{email}}`, `{{password}}`, `{{apiKey}}` and `{{iamBaseUrl}}` in them, and the URL and the value of a header
of the exchange `{{apiKey}}` and `{{iamBaseUrl}}`. A request with a URL of its own has the API key where one of
these names it, and nowhere else.

`codeq auth set` keeps a token that you have from somewhere else.

```bash
codeq auth login --iam-base-url https://id.example.com/v1/accounts --email you@example.com
```

```text
codeq auth login [flags]

      --audience string                Audience of the token (default codeq-producer)
      --content-type string            Content-Type of the login (default application/json)
      --email string                   Email address
      --exchange-content-type string   Content-Type of the exchange (default application/json)
      --exchange-header stringArray    Header of the exchange, as Key: Value (repeatable)
      --exchange-method string         HTTP method of the exchange (default POST)
      --exchange-token-path string     Where the token is in the answer to the exchange (default accessToken)
      --exchange-url string            URL of the exchange
      --header stringArray             Header of the login, as Key: Value (repeatable)
      --login-url string               URL of the login
      --method string                  HTTP method of the login (default POST)
      --no-exchange                    Keep the token of the login itself
      --no-prompt                      Ask nothing, and fail when something is missing
      --password string                Password. Better let the command ask: others can see a command line
      --payload string                 Body of the login
      --payload-file string            File with the body of the login
      --save                           Keep these settings in the profile, for the next login (default true)
      --scope stringArray              Scope of the token (repeatable)
      --tenant-id string               Tenant of the token
      --token-path string              Where the token is in the JSON of the answer, with dots (default idToken)
```

### codeq auth set

Keep a token in the profile.

```bash
codeq auth set --producer-token "$TOKEN"
```

```text
codeq auth set [flags]

      --admin                   Send X-Role: ADMIN with this profile
      --producer-token string   Token of a producer or an administrator
      --worker-token string     Token of a worker, a JWT
```

### codeq auth show

Show the profile, with a part of each secret only.

```bash
codeq auth show
```

```text
codeq auth show [flags]

  -o, --output format   json, yaml or table (default a line for each setting)
```

### codeq auth whoami

Show what the server reads in the token: tenant, scopes and end.

```bash
codeq auth whoami
```

```text
codeq auth whoami [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
      --worker          Ask about the token that codeq worker start uses
```

### codeq callback

The server tells the webhook of a task how the task has ended, and tries again while it gets no 2xx. After the last
attempt the callback has failed, and stays until it is redelivered or its task is gone.

### codeq callback list

Lists the callbacks that have failed, or the ones that are still tried, each with its last error. -o json also has
the webhook, and how often the server has tried.

```bash
codeq callback list --state pending
```

```text
codeq callback list [flags]

      --cursor string   Go on where a list with a limit has ended
      --limit int       Print that many callbacks at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
      --state string    Which callbacks: failed, or pending for the ones that are still tried (default "failed")
```

### codeq callback redeliver

Has the server send a callback that has failed again, as if it were a new one, and does not wait for that. A callback
that has arrived, or whose task is gone, is not found.

```bash
codeq callback redeliver evt-9f2c51d07a3be846-4ba7c340-fc2a-4aa5-90f3-f56cd4edac61
```

```text
codeq callback redeliver <callback> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq cluster

Shows and changes the members of a Raft cluster while it serves tasks.

The token needs the scope `codeq:operator`, and every member takes the request.
A command that is interrupted can be run again: the cluster goes on from where it is.

### codeq cluster add

Makes a node a member of every shard group and waits until it votes.

Start the node first, with `raft.join` and an empty data directory. Its log says what it waits for.

```bash
codeq cluster add node-4 --raft-addr node-4:7000 --http-addr http://node-4:8080
```

```text
codeq cluster add <id> [flags]

      --http-addr string   HTTP base URL the other nodes reach it at (required)
  -o, --output format      json, which is the answer of the server as it is, yaml or table (default one line)
      --raft-addr string   Address the other nodes reach its Raft listener at, host:port (required)
      --timeout duration   How long to wait for the node to catch up (default 10m0s)
```

### codeq cluster members

List the members of every shard group.

```bash
codeq cluster members
```

```text
codeq cluster members [flags]

      --json            The same as -o json
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq cluster remove

Takes a node out of every shard group, whether it runs or not.

The server refuses when too few members would be left to confirm a write. With `--force` it goes as far as
the members that are left can still decide together, without one to spare.

When so many members are lost for good that the others have no leader any more, `--force` tells the node at
`--base-url` to go on without the lost member when it starts the next time. Ask one that names every node that is
left (`codeq cluster members`), give up every lost member there, and restart it within the hour. The others that
are left stop as soon as they notice, and go on with it when they start again: each may have writes that the
others lack, so the cluster waits for all of them. A lost node must never start again with the data it had.

```bash
codeq cluster remove node-3
```

```text
codeq cluster remove <id> [flags]

      --force              Remove it although the cluster tolerates no further failure after it
  -o, --output format      json, which is the answer of the server as it is, yaml or table (default one line)
      --timeout duration   How long to try (default 2m0s)
```

### codeq cluster status

Shows which node leads each shard, as the node knows it that answers, and what that node is in the shard. Any token
may ask. `codeq cluster members` shows what the leader knows about every member.

```bash
codeq cluster status
```

```text
codeq cluster status [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq cluster transfer

Hands the leadership of every shard group to one member: the one that is named, or the one that suits best.

```bash
codeq cluster transfer node-2
```

```text
codeq cluster transfer [id] [flags]

  -o, --output format      json, which is the answer of the server as it is, yaml or table (default one line)
      --timeout duration   How long to try (default 2m0s)
```

### codeq dlq list

List the dead-lettered tasks of a queue, with their errors.

```bash
codeq dlq list render_video
```

```text
codeq dlq list <queue> [flags]

      --cursor string          Go on where a list with a limit has ended
      --limit int              Print that many tasks at most (default all)
      --metadata stringArray   Only tasks with this metadata, as key=value (repeatable)
  -o, --output format          json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq dlq requeue

Puts the dead-lettered tasks that are there now back in their queue, each with all of its attempts. `codeq task
requeue` does that for a single one.

```bash
codeq dlq requeue render_video --limit 10
```

```text
codeq dlq requeue <queue> [flags]

      --limit int       Requeue that many tasks at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq init

Keeps the address of a server and its tokens in a profile, and asks for what no flag says. The commands after it
use that profile. With `--profile` it changes the one with that name, and what it is not told stays as it was.

The identity service is the one of `codeq auth login`. Leave it out when you have a token.

```bash
codeq init --base-url https://codeq.example.com --ca-cert ca.crt
```

```text
codeq init [flags]

      --admin                   Send X-Role: ADMIN with this profile
      --base-url string         URL of the server (default http://localhost:8080)
      --iam-api-key string      API key for the identity service
      --iam-base-url string     URL of the identity service, for codeq auth login
      --no-prompt               Ask nothing
      --producer-token string   Token of a producer or an administrator
      --worker-token string     Token of a worker, a JWT
```

### codeq install

Writes a stack for Docker Compose, or the values for the Helm chart, and prints the command that starts it.
With `--execute` it runs that command as well.

The size dev is for a machine of a developer: one node, and the token dev-token for everything. With `--execute`
the profile is for that server then, unless it has the address or a token of another one.

```bash
codeq install --target docker --size dev --execute --no-prompt
```

```text
codeq install [flags]

      --build                         Build the codeQ server image locally with docker build before launching (target=docker)
      --build-context string          Docker build context (defaults to repo root)
      --chart string                  Helm chart: a path, or a reference such as oci://ghcr.io/osvaldoandrade/charts/codeq (default "./helm/codeq")
      --domain string                 Ingress host for Kubernetes
      --execute                       Run docker compose or helm after generating files
      --identity-audience string      Producer token audience (default "codeq-producer")
      --identity-service-url string   Producer identity service base URL (default "https://issuer.example.com")
      --image string                  codeQ server image (default ghcr.io/osvaldoandrade/codeq-service:latest for docker, the one of the chart's release for kubernetes)
      --namespace string              Kubernetes namespace (default "codeq")
      --no-prompt                     Disable interactive wizard prompts
      --output-dir string             Directory for generated install files (default "codeq-install")
      --release string                Helm release name (default "codeq")
      --size string                   Install size: dev|small|medium|large (default "small")
      --target string                 Install target: docker|kubernetes
      --webhook-hmac-secret string    Webhook HMAC secret; generated when empty
      --worker-audience string        Worker token audience (default "codeq-worker")
      --worker-issuer string          Worker token issuer (default "https://issuer.example.com")
      --worker-jwks-url string        Worker JWKS URL (default "https://issuer.example.com/.well-known/jwks.json")
```

### codeq queue inspect

Show how many tasks a queue has, on one line.

```bash
codeq queue inspect render_video
```

```text
codeq queue inspect <queue> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq queue list

Lists the queues, with how many of their tasks are ready, delayed, in progress and dead-lettered. A queue is there
while it has a task that has not finished or is dead-lettered, and while it is paused.

```bash
codeq queue list
```

```text
codeq queue list [flags]

      --all-tenants     The queues of every tenant. Needs the scope codeq:operator
      --cursor string   Go on where a list with a limit has ended
      --limit int       Print that many queues at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq queue pause

Stops the deliveries of a queue until `codeq queue resume`. Tasks can still be created, and workers finish the ones
that they have. A queue that is paused already keeps its reason.

```bash
codeq queue pause render_video --reason 'the GPU nodes are down'
```

```text
codeq queue pause <queue> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
      --reason string   Why, for people
```

### codeq queue purge

Deletes the tasks of a queue that wait in one state, for good, with their results. It also takes the ones that
arrive meanwhile, and workers go on claiming unless the queue is paused. Tasks that a worker holds stay.

```bash
codeq queue purge render_video --state dlq
```

```text
codeq queue purge <queue> [flags]

      --limit int       Delete that many tasks at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
      --state string    Which tasks: ready, delayed or dlq (required)
  -y, --yes             Do it without a question
```

### codeq queue resume

End the pause of a queue.

```bash
codeq queue resume render_video
```

```text
codeq queue resume <queue> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
      --reason string   Why, for the audit trail
```

### codeq queue stats

Show how many tasks a queue has, and what holds them back.

```bash
codeq queue stats render_video
```

```text
codeq queue stats <queue> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq schedule apply

Creates a schedule, or replaces what it has with what is in the file: the cron rule, and the task that the server
creates each time. `codeq apply` does the same for several schedules, topics and subscriptions in one file.

```bash
echo '{cron: 0 3 * * *, timezone: America/Sao_Paulo, command: SYNC}' > nightly.yaml
codeq schedule apply nightly -f nightly.yaml
```

```text
codeq schedule apply <schedule> [flags]

  -f, --file string     File with the spec, in YAML or JSON, or - for the standard input (required)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq schedule delete

Deletes a schedule. The tasks that it has created stay. It is no error when there is no such schedule.

```bash
codeq schedule delete nightly
```

```text
codeq schedule delete <schedule> [flags]

  -y, --yes   Do it without a question
```

### codeq schedule get

Show a schedule, with its last runs.

```bash
codeq schedule get nightly
```

```text
codeq schedule get <schedule> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq schedule list

List the schedules, with the time of their next task.

```bash
codeq schedule list
```

```text
codeq schedule list [flags]

      --cursor string   Go on where a list with a limit has ended
      --limit int       Print that many schedules at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq schedule pause

Stop a schedule, and keep it.

```bash
codeq schedule pause nightly
```

```text
codeq schedule pause <schedule> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq schedule resume

Let a paused schedule go on, from now.

```bash
codeq schedule resume nightly
```

```text
codeq schedule resume <schedule> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq schedule run

Creates a task of a schedule now, also while it is paused. The times of the schedule stay as they are.

```bash
codeq schedule run nightly
```

```text
codeq schedule run <schedule> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq task cancel

Withdraws a task. One that waits ends at once. For one that a worker holds the worker is told, and decides
how the task ends.

```bash
codeq task cancel 4ba7c340-fc2a-4aa5-90f3-f56cd4edac61 --reason 'the order was withdrawn'
```

```text
codeq task cancel <id> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
      --reason string   Why, for people
```

### codeq task cleanup

Deletes the finished tasks whose retention has ended, with their results. The server does that by itself a little
later, so this is for a disk that is full.

```bash
codeq task cleanup --before 2030-01-31T08:00:00Z
```

```text
codeq task cleanup [flags]

      --before time     Only those whose retention ended before this time, as 2030-01-31T08:00:00Z (default now)
      --limit int       Delete that many tasks at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
  -y, --yes             Do it without a question
```

### codeq task create

Creates a task, which waits in the queue with the name in `--event` until a worker claims it.

When the answer of the server gets lost, or no node leads the cluster, the command sends the task again for up
to 30 seconds. That makes no second task: without a key of yours it gives the task an ID before it sends it.

```bash
codeq task create --event render_video --priority 5 --payload '{"jobId":500}'
```

```text
codeq task create [flags]

      --command string           Another name for --event
      --concurrency-key string   Key of tasks of which only so many run at once, for example a customer
      --concurrency-limit int    How many that are, 1 to 10000 (default what the topic says, or 1)
      --dedup-key string         Key of what the task does. Another one is not created while one with it waits
      --delay duration           How long from now it can be claimed, such as 90s or 1h30m
      --delay-seconds int        The same in seconds
      --event string             Queue of the task (required)
      --expires-at time          When it ends unless it is done, for a topic with such deadlines
      --idempotency-key string   Key of this create. A second task with it is not created
      --max-attempts int         How often the task is delivered at most (default what the topic says)
      --max-deferrals int        How often it may be given back unused (default what the server says)
      --metadata stringArray     What to keep with the task, as key=value (repeatable)
  -o, --output format            json, which is the answer of the server as it is, yaml or table (default one line)
      --payload string           JSON value for the worker (required)
      --priority int             Priority, 0 to 9: the highest one goes first
      --run-at time              When it can be claimed, as 2030-01-31T08:00:00Z (default at once)
      --task-id string           ID of the task. A second task with it is not created
      --trace-parent string      Trace that the task belongs to, as in the header traceparent
      --trace-state string       The header tracestate of that trace
      --webhook string           URL that gets the result
```

### codeq task delete

Deletes a task with its result, for good. A task that a worker holds cannot be deleted: `codeq task cancel`
withdraws it.

```bash
codeq task delete 4ba7c340-fc2a-4aa5-90f3-f56cd4edac61
```

```text
codeq task delete <id> [flags]

  -y, --yes   Do it without a question
```

### codeq task get

Show a task, with its last attempts.

```bash
codeq task get 4ba7c340-fc2a-4aa5-90f3-f56cd4edac61 -o table
```

```text
codeq task get <id> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default json)
```

### codeq task list

List the tasks of a queue that are in one state.

```bash
codeq task list render_video --state inProgress
```

```text
codeq task list <queue> [flags]

      --cursor string          Go on where a list with a limit has ended
      --limit int              Print that many tasks at most (default all)
      --metadata stringArray   Only tasks with this metadata, as key=value (repeatable)
  -o, --output format          json, which is the answer of the server as it is, yaml or table (default table)
      --state string           ready, delayed, inProgress, dlq, completed, failed or cancelled (required)
```

### codeq task requeue

Give a dead-lettered task all of its attempts again.

```bash
codeq task requeue 4ba7c340-fc2a-4aa5-90f3-f56cd4edac61
```

```text
codeq task requeue <id> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq task result

Show the result of a task that has finished.

```bash
codeq task result 4ba7c340-fc2a-4aa5-90f3-f56cd4edac61
```

```text
codeq task result <id> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default json)
```

### codeq topic

A topic has the rules for the queue of the same name: how often a task is delivered, for example, and how many
run at once. A queue works without one, by the settings of the server. A topic can also have subscriptions: each
gets every message that is published to the topic, in a queue of its own.

### codeq topic apply

Creates a topic, or replaces its policy with the one in the file. A setting that the file does not have goes back
to its default. `codeq apply` does the same for several topics, subscriptions and schedules in one file.

```bash
echo '{priorityTiers: [0, 5], maxAttempts: 3}' > policy.yaml
codeq topic apply render_video -f policy.yaml
```

```text
codeq topic apply <topic> [flags]

  -f, --file string     File with the spec, in YAML or JSON, or - for the standard input (required)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq topic delete

Deletes a topic with its policy. The tasks stay in the queue, and the settings of the server apply to them. It is
no error when there is no such topic.

```bash
codeq topic delete render_video
```

```text
codeq topic delete <topic> [flags]

  -y, --yes   Do it without a question
```

### codeq topic get

Show a topic, with its policy.

```bash
codeq topic get render_video
```

```text
codeq topic get <topic> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq topic list

List the topics.

```bash
codeq topic list
```

```text
codeq topic list [flags]

      --cursor string   Go on where a list with a limit has ended
      --limit int       Print that many topics at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq topic publish

Gives a message to each subscription of the topic whose filter lets it through, as a task in the queue
`<topic>:<subscription>`. The task has the ID `<message ID>:<subscription>`. It is no error when no subscription gets
the message, and the server keeps nothing of it then.

When the answer of the server gets lost, or no node leads the cluster, the command sends the message again for up
to 30 seconds. That makes no task twice: without `--message-id` it gives the message an ID before it sends it.

```bash
codeq topic publish orders --message-id order-4711 --payload '{"total":12}' --metadata region=eu
```

```text
codeq topic publish <topic> [flags]

      --concurrency-key string   Key of tasks of which only so many run at once, for example a customer
      --concurrency-limit int    How many that are, 1 to 10000 (default what the subscription says, or 1)
      --delay duration           How long from now it can be claimed, such as 90s or 1h30m
      --max-attempts int         How often each task is delivered at most (default what the subscription says)
      --max-deferrals int        How often it may be given back unused (default what the server says)
      --message-id string        ID of the message. A second message with it is not published
      --metadata stringArray     What the filters of the subscriptions look at, as key=value (repeatable)
  -o, --output format            json, which is the answer of the server as it is, yaml or table (default one line)
      --payload string           JSON value for the worker (required)
      --priority int             Priority, 0 to 9: the highest one goes first
      --run-at time              When it can be claimed, as 2030-01-31T08:00:00Z (default at once)
      --trace-parent string      Trace that each task belongs to, as in the header traceparent
      --trace-state string       The header tracestate of that trace
      --webhook string           URL that gets the result
```

### codeq topic subscription

Each subscription of a topic gets every message that its filter lets through, as a task in a queue of its own. Its
workers claim from the queue `<topic>:<subscription>`.

### codeq topic subscription apply

Creates a subscription of a topic, or replaces its policy and its filter with what is in the file. The policy has
the settings of a topic, and the filter is the metadata that a message has to have.

```bash
echo '{priorityTiers: [0], maxAttempts: 3, filter: {metadata: {region: eu}}}' > billing.yaml
codeq topic subscription apply orders billing -f billing.yaml
```

```text
codeq topic subscription apply <topic> <subscription> [flags]

  -f, --file string     File with the spec, in YAML or JSON, or - for the standard input (required)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default one line)
```

### codeq topic subscription delete

Deletes a subscription. While tasks wait in its queue the server refuses that, unless `--purge` deletes them as
well. The tasks that workers hold stay, and can be finished. It is no error when there is no such subscription.

```bash
codeq topic subscription delete orders billing
```

```text
codeq topic subscription delete <topic> <subscription> [flags]

      --purge   Delete the tasks that wait in its queue as well. Needs the scope codeq:queues:manage too
  -y, --yes     Do it without a question
```

### codeq topic subscription get

Show a subscription, with its policy and its filter.

```bash
codeq topic subscription get orders billing
```

```text
codeq topic subscription get <topic> <subscription> [flags]

  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq topic subscription list

List the subscriptions of a topic.

```bash
codeq topic subscription list orders
```

```text
codeq topic subscription list <topic> [flags]

      --cursor string   Go on where a list with a limit has ended
      --limit int       Print that many subscriptions at most (default all)
  -o, --output format   json, which is the answer of the server as it is, yaml or table (default table)
```

### codeq version

Print the version of this command line, or that of the server.

```bash
codeq version --server
```

```text
codeq version [flags]

  -o, --output format   json, yaml or table (default one line, and a table with --server)
      --server          Ask the server which version it runs
```

### codeq worker start

Claims the tasks of the queues in `--events`, and prints a line for each. It does no work: `--ack` says what becomes
of them.

```text
abandon   back to the queue, to be claimed again after 5 seconds. That is no failed attempt
complete  done, with a small result
nack      back to the queue as a failed attempt, to be claimed again after --nack-delay seconds
none      nothing: they stay claimed until the lease ends
```

The token needs the scope `codeq:claim`, `codeq:nack` for abandon and nack, and `codeq:result` for complete. The command
goes on until it is interrupted, or until the server refuses its token or its events.

```bash
codeq worker start --events render_video --ack complete
```

```text
codeq worker start [flags]

      --ack string          What becomes of the tasks: abandon, complete, nack or none (default "abandon")
      --concurrency int     How many tasks to claim at the same time (default 1)
      --events string       Queues to claim from, with commas between them (required)
      --lease-seconds int   How long a task stays claimed when the worker is gone (default 60)
      --nack-delay int      How many seconds a task waits after a nack (default 5)
```

## Requests and scopes

A token needs one of the scopes in a row for the request in it, and [Scopes](security/scopes.md) says what else
each of them opens. With `--all-tenants` a list needs `codeq:operator`, and without it one of the others.

| Command | Request | Scope |
|---|---|---|
| `codeq admin backup` | `POST /v1/codeq/admin/cluster/backup` | `codeq:operator` |
| `codeq apply` | `GET /v1/codeq/admin/topics/{topicName}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq apply` | `GET /v1/codeq/admin/topics/{topicName}/subscriptions/{name}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq apply` | `GET /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq apply` | `PUT /v1/codeq/admin/topics/{topicName}` | `codeq:topics:manage` or `codeq:admin` |
| `codeq apply` | `PUT /v1/codeq/admin/topics/{topicName}/subscriptions/{name}` | `codeq:topics:manage` or `codeq:admin` |
| `codeq apply` | `PUT /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq audit list` | `GET /v1/codeq/admin/audit` | `codeq:queues:read`, `codeq:admin` or `codeq:operator` |
| `codeq auth whoami` | `GET /v1/codeq/whoami` | none |
| `codeq callback list` | `GET /v1/codeq/admin/callbacks` | `codeq:dlq:manage` or `codeq:admin` |
| `codeq callback redeliver` | `POST /v1/codeq/admin/callbacks/{id}/redeliver` | `codeq:dlq:manage` or `codeq:admin` |
| `codeq cluster add` | `POST /v1/codeq/admin/cluster/members` | `codeq:operator` |
| `codeq cluster members` | `GET /v1/codeq/admin/cluster/members` | `codeq:operator` |
| `codeq cluster remove` | `DELETE /v1/codeq/admin/cluster/members/{id}` | `codeq:operator` |
| `codeq cluster status` | `GET /v1/codeq/raft/status` | none |
| `codeq cluster transfer` | `POST /v1/codeq/admin/cluster/transfer` | `codeq:operator` |
| `codeq dlq list` | `GET /v1/codeq/admin/queues/{command}/tasks` | `codeq:queues:read` or `codeq:admin` |
| `codeq dlq requeue` | `GET /v1/codeq/admin/queues/{command}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq dlq requeue` | `POST /v1/codeq/admin/queues/{command}/dlq/requeue` | `codeq:dlq:manage` or `codeq:admin` |
| `codeq queue inspect` | `GET /v1/codeq/admin/queues/{command}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq queue list` | `GET /v1/codeq/admin/queues` | `codeq:queues:read`, `codeq:admin` or `codeq:operator` |
| `codeq queue pause` | `POST /v1/codeq/admin/queues/{command}/pause` | `codeq:queues:manage` or `codeq:admin` |
| `codeq queue purge` | `POST /v1/codeq/admin/queues/{command}/purge` | `codeq:queues:manage` or `codeq:admin` |
| `codeq queue resume` | `POST /v1/codeq/admin/queues/{command}/resume` | `codeq:queues:manage` or `codeq:admin` |
| `codeq queue stats` | `GET /v1/codeq/admin/queues/{command}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq schedule apply` | `GET /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule apply` | `PUT /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule delete` | `DELETE /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule get` | `GET /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule list` | `GET /v1/codeq/admin/schedules` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule pause` | `GET /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule pause` | `PUT /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule resume` | `GET /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule resume` | `PUT /v1/codeq/admin/schedules/{name}` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq schedule run` | `POST /v1/codeq/admin/schedules/{name}/run` | `codeq:schedules:manage` or `codeq:admin` |
| `codeq task cancel` | `POST /v1/codeq/tasks/{id}/cancel` | none |
| `codeq task cleanup` | `POST /v1/codeq/admin/tasks/cleanup` | `codeq:dlq:manage` or `codeq:admin` |
| `codeq task create` | `POST /v1/codeq/tasks` | none |
| `codeq task delete` | `DELETE /v1/codeq/admin/tasks/{id}` | `codeq:dlq:manage` or `codeq:admin` |
| `codeq task get` | `GET /v1/codeq/tasks/{id}` | none |
| `codeq task list` | `GET /v1/codeq/admin/queues/{command}/tasks` | `codeq:queues:read` or `codeq:admin` |
| `codeq task requeue` | `POST /v1/codeq/admin/tasks/{id}/requeue` | `codeq:dlq:manage` or `codeq:admin` |
| `codeq task result` | `GET /v1/codeq/tasks/{id}/result` | none |
| `codeq topic apply` | `GET /v1/codeq/admin/topics/{topicName}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq topic apply` | `PUT /v1/codeq/admin/topics/{topicName}` | `codeq:topics:manage` or `codeq:admin` |
| `codeq topic delete` | `DELETE /v1/codeq/admin/topics/{topicName}` | `codeq:topics:manage` or `codeq:admin` |
| `codeq topic get` | `GET /v1/codeq/admin/topics/{topicName}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq topic list` | `GET /v1/codeq/admin/topics` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq topic publish` | `POST /v1/codeq/topics/{topicName}/publish` | none |
| `codeq topic subscription apply` | `GET /v1/codeq/admin/topics/{topicName}/subscriptions/{name}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq topic subscription apply` | `PUT /v1/codeq/admin/topics/{topicName}/subscriptions/{name}` | `codeq:topics:manage` or `codeq:admin` |
| `codeq topic subscription delete` | `DELETE /v1/codeq/admin/topics/{topicName}/subscriptions/{name}` | `codeq:topics:manage` or `codeq:admin` |
| `codeq topic subscription get` | `GET /v1/codeq/admin/topics/{topicName}/subscriptions/{name}` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq topic subscription list` | `GET /v1/codeq/admin/topics/{topicName}/subscriptions` | `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin` |
| `codeq version` | `GET /version` | none, and no token |
| `codeq worker start` | `POST /v1/codeq/tasks/claim` | `codeq:claim` |
| `codeq worker start` | `POST /v1/codeq/tasks/{id}/defer` | `codeq:nack` |
| `codeq worker start` | `POST /v1/codeq/tasks/{id}/result` | `codeq:result` |
| `codeq worker start` | `POST /v1/codeq/tasks/{id}/nack` | `codeq:nack` |
