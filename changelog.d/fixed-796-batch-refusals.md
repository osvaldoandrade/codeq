- A refused item of a batch no longer decides about the whole batch. When nothing of a
  batch of results was stored and one item was `CANCELLED` for a task that nobody has
  asked to cancel, the answer was `409 cancel_not_requested` instead of `200` with an
  answer for each item, even when the leader was missing or the outcome of the others
  was unknown
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- When the leader changes, a batch create with a refused item goes to the new leader
  like any other. Its valid items were answered with `leader_unavailable`
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
