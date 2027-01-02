# Findings

What was found in the Go server, or in how it can be compared, while porting it. Each entry says
what was done about it.

| Unit | Where | What | Done |
|---|---|---|---|
| http | `POST /v1/codeq/tasks/{id}/result` with a `result` that is no object | The message quotes the JSON library of Go and names a Go type: `json: cannot unmarshal number into Go struct field SubmitResultRequest.result of type map[string]interface {}` | The code and the status stay, the message has other words (ADR 0032) |
| store-tasks | The task of an idempotency key is there and cannot be read | A create that comes again makes a second task | Corrected: the create fails until the task can be read |
| store-sweeps | A delayed task is past its deadline, and its identity cannot be decoded | The move of the delayed tasks fails, and with it every claim of the queue | Corrected: one record never stops a queue |
| store-expiry | One identity cannot be decoded | The sweep of the deadlines stops at it for good, and the payloads behind it stay | Corrected: the sweep goes on behind it |
| consensus-state | A power cut without `fsyncOnCommit` takes entries that a node has applied, and a regular snapshot comes before its next start | The state with the lost writes becomes a valid snapshot, so the nodes differ | Corrected: a state in doubt is not written to a snapshot |
| consensus-state | An entry cannot be applied, and a regular snapshot comes before the next start | The record stops, so that the next start applies the entry again. The snapshot is newer than the record: the start trusts it, and the write is gone from this node for good | Corrected: no snapshot after an entry has failed, until the next start |
| consensus-state | At a start the record of the last applied entry does not count, the newest snapshot cannot be read, and the log reaches back to the one before it (`raft.trailingLogs` is raised, or the process died before it cut the log). With the default settings the process ends with `log not found` instead | The node takes the place of the newest for that of its state. If the log has no write behind it, the node answers `GET /v1/codeq/tasks/:id` and `/result` at once, from a state that lacks what it has answered from before, until the log is applied. Only `/readyz` says that it is not ready | Corrected: what was loaded says how far the state is |
| server | The port for producers is taken, and a worker connects to its own port at that moment | The start neither succeeds nor fails: nobody tells the stream of the worker to end | Corrected: a start that fails ends the streams |
| core-schedules | The timezone `Local` of a schedule | It is accepted and is the zone of the machine that leads | Kept |
| core-schedules | `@every -5m`, `@every 0s` and `@every 500ms` | They are accepted and fire every second | Kept |

`port/gap/defects/run.sh` shows these nine (not the first one) on the Go server.

Three of them begin with a record that cannot be decoded: the task of an idempotency key, the
identity of a delayed task, and an identity that the sweep of the deadlines meets. Nothing in
normal operation writes such a record. It takes a damaged disk, a tool that writes into the store,
or a later version with another form.

Reading the code suggests the following. Nobody has shown them on a server:

| Unit | Where | What |
|---|---|---|
| server | `pkg/server/server.go` | SIGTERM before the handler of signals is there ends the process without a drain |
| server | `internal/bootstrap/server/drain.go` | Requests that are cut at the end of a stop can meet a closed store |
| engine, store-base | `diskguard/guard.go`, `reconcileTracker.shouldRunAt` | Intervals are measured with the clock of the wall, which can jump |
| store-reads | `collectTTLHits` | An error of the iterator is ignored |
| server | `firstLead.Confirm` | It confirms the leadership with the weaker check |
| membership | `Client.Ready` in `peerreport` | It does not check which node has answered |
