- `GET /v1/codeq/admin/topics` lists the topics of the token's tenant in the order
  of their names, each with its policy and its version. It answers up to `limit`
  topics (100 by default, 500 at most) and a `nextCursor` for the next page. It needs
  the scope `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin`. A node of an
  older release answers `404`
  ([#887](https://github.com/osvaldoandrade/codeq/issues/887)).
- `GET /v1/codeq/admin/topics/{topicName}` takes a token with `codeq:queues:read` too,
  where an older release answers `403`. Nothing changes for storing and deleting a
  topic ([#887](https://github.com/osvaldoandrade/codeq/issues/887)).
- `GET /v1/codeq/admin/schedules` takes `limit` and `cursor` too, and then answers one
  page. Without them it answers every schedule, as before. An older release ignored
  both, so a client that already sends a `limit` now has to follow `nextCursor` until
  there is none ([#887](https://github.com/osvaldoandrade/codeq/issues/887)).
