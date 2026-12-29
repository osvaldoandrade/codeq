- The server and the Go clients give a task or a message without an ID one that begins with
  the time, a UUID of version 7. The IDs used to be random. Tasks that were created one
  after the other lie side by side on the disk now, so workers claim about twice as many
  tasks a second from a backlog that does not fit into memory
  ([figures](https://github.com/osvaldoandrade/codeq/blob/main/docs/performance.md#ids-that-begin-with-the-time)),
  and the server removes finished tasks two to four times as fast. There is nothing to do.
  Tasks that you have keep their IDs, and the gain grows as they go
  ([#986](https://github.com/osvaldoandrade/codeq/issues/986)).
- Everybody who sees an ID can tell from it when the task was created. If your clients make
  up random IDs, let them begin with the time too, or leave them to the server
  ([#986](https://github.com/osvaldoandrade/codeq/issues/986)).
