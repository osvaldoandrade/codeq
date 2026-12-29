# Web console

The server has a web console for the people who look after its queues. It shows which
queues are deep and why, opens a failed task with its error, and pauses, requeues or
purges without a command to put together. It is a page in the browser that calls the
same HTTP API as any other client, with the token of the person who uses it. So
somebody sees and does there what the token allows, and nothing else.
[ADR 0027](adr/0027-embedded-web-console.md) explains the design.

## Turning it on

The console is off until you set `console.enabled`, or `CONSOLE_ENABLED=true` in the
environment:

```yaml
console:
  enabled: true
```

It is then at `/console/`, on the port of the API. There is nothing to install: the
page and its files are in the binary, and the browser loads nothing from another
server, so it works in a network without access to the internet too.

Every node of a cluster can serve it, and it does not matter which one you open. Set it
once every node runs v0.9.0, and delete it before a node goes back: an older server
does not start with a key that it does not know. The chart has it as
[`config.console.enabled`](../helm/codeq/README.md#web-console). To try it, start the
[Compose files for development](../deploy/docker-compose/local-dev/README.md), which
turn it on.

## Signing in

The console asks for a bearer token, the same one with which you would call the
administrative routes yourself. codeQ has no users of its own: your identity provider
issues the token, and [Scopes](security/scopes.md) says what has to be in it.

The token stays in the tab until you sign out or close the tab, so a link that you open
in a new tab can ask for it again. Ten minutes before the token ends, the console says
so. When it has ended, sign in with a new one, and you are where you were.

## The views

The navigation has only the views that the server offers and that the token may open.

| View | What it shows | What you can do there | Scope |
|---|---|---|---|
| Queues | The queues of the tenant with their state and the number of their tasks. For one queue what holds it up, its limits and the task that is next | Pause, resume, purge | `codeq:queues:read`, and `codeq:queues:manage` for the actions |
| Tasks | A task with its payload, result, error, progress and metadata, and how each attempt ended. The tasks of a queue by state and metadata | Cancel, requeue, delete | None for a task of the tenant, and `codeq:queues:read` for the lists. `codeq:tasks:cancel` to cancel, `codeq:dlq:manage` to requeue and delete |
| Dead letters | The queues that have some, with the last error, and the failed tasks of each | Requeue one, or all of a queue | `codeq:queues:read`, and `codeq:dlq:manage` for the actions |
| Callbacks | The [callbacks](callbacks.md) that the server has given up, with the webhook and the last error, and the ones that are still on their way | Send one again, or all of a page | `codeq:dlq:manage` |
| Schedules | The rule, the next run, and what became of the last ten | Pause, resume, run now, edit | `codeq:schedules:manage` |
| Topics | The topics with their policies. For one topic its [subscriptions](subscriptions.md): how the queue of each is doing, and which messages it gets | Edit a policy, or set one for a queue without a topic. Add, edit or delete a subscription | `codeq:queues:read`, and `codeq:admin` for the actions |
| Audit | What administrators did, by action, target, actor and time | – | `codeq:queues:read`, or `codeq:operator` for every tenant |
| Cluster | The nodes: who leads, who does not answer, how far each is behind. The shards with their leader and applied index. The build of the node that you have opened | – | `codeq:operator` |

`codeq:admin` opens all of them except Cluster.

What you change goes through the API, so it is in the [audit trail](audit.md) like the
call of a script. To purge a queue, to delete a subscription, and to cancel or delete a
task, you first type its name. If the answer to a change does not arrive, the console
says that nobody knows whether it happened: look before you repeat it.

### The state of a queue

| State | What it means |
|---|---|
| Working | Workers hold tasks of it |
| Just arrived | Tasks are ready, and the next one was created less than ten seconds ago |
| No worker | The next task has been there for longer, and no worker holds one. Look whether the workers run and may claim this queue |
| At its limit | As many tasks are in progress as `maxConsumers` in its policy allows |
| Tenant at its limit | All queues of the tenant together have as many in progress as the server allows a tenant |
| Waiting for a key | Every task that is ready shares a [concurrency key](dispatch-limits.md#tasks-that-share-a-key) with one in progress |
| Held to its rate | The next task waits for its turn under `maxDispatchPerSecond` |
| Paused | Somebody has [paused](../README.md#pause-resume-and-purge-a-queue) it |
| Delayed | It has only tasks whose time has not come |
| Only dead letters | Nothing waits, and somebody has to decide about the tasks that failed |

## What it costs the server

While the page is in the foreground, a list asks again five seconds after the last
answer. When an answer took long, the console waits nineteen times as long as it took,
so an open page keeps the server busy for a twentieth of the time at most. After a
failure it waits longer each time. "Live" turns this off, and "Refresh" asks at once.

The list of queues takes one request for up to 500 queues, and one more for each row in
view that has ready tasks, for the task that is next. The server counts the entries of a
queue when it is asked, so the list costs the most in a tenant with many long queues.
The page of a topic asks in the same way for the queue of each subscription in view.
For the view Cluster the leader asks every node. What takes long there is a node that is
away, which is no work for the others, so the console keeps to the five seconds.

## Security

- **The API decides.** The console offers what the scopes in the token allow, and the
  API checks each request again.
- **The page has no secrets.** Everybody who reaches `/console` gets the same page
  without a token. It tells the version of the server and the names of its views.
- **The token goes to your server only.** The browser keeps it in the `sessionStorage`
  of the tab and sends it in the header `Authorization`. It is in no cookie, no
  address and no log.
- **Nothing foreign runs in the page.** A script in it could read the token. So the
  content security policy allows only the files of the server, no inline script and no
  frame around the page, and makes the browser refuse to turn a text into markup. What
  a producer has written into a task is shown as text, with a sign in the place of
  characters that nobody would see.

Give people a token with the scopes that they need: `codeq:queues:read` is enough to
look at queues and tasks. And expose `/console` with the same care as the API, with
[TLS](security/transport.md) and only to the networks where your operators are.

A token without `codeq:tasks:cancel` gets no button to cancel a task. The API itself
[lets it cancel](security/scopes.md) what it may create.

## Behind a proxy

The page uses relative addresses, so it also works below a path prefix, when the API is
below the same one: `/codeq/console/` next to `/codeq/v1/codeq/`. The proxy has to pass
`/console` and `/v1/codeq`. Pass `/version` as well to see the build of the node in the
view Cluster.

## Browsers

The console needs Chrome or Edge 116, Firefox 135, Safari 18.4 or a later version, with
JavaScript turned on. It follows the light or dark setting of the system, works on a
narrow screen, and everything in it can be reached with the keyboard.

## What it leaves to other tools

- **Changing the cluster.** `codeq cluster` adds, removes and replaces nodes
  ([Operating a cluster](cluster-operations.md)).
- **Backups.** A backup stays with the command line: `codeq cluster backup` writes all
  that the cluster stores to a file that has to be kept safe ([Recovery](recovery.md)).
- **Creating and deleting.** Tasks and messages, new schedules, the deletion of a schedule
  or a topic and the cleanup of finished tasks are for the [API](api.md).
- **What happened over time, and how full the disk is.** The metrics have both, with a
  dashboard and alerts ([Observability](observability.md)).
