- From v0.9.0 the callback to the `webhook` of a task or a schedule follows only the
  redirects `307` and `308`. After a `301`, `302` or `303` the server sends a `GET`
  without a body to the new URL today, and takes a `2xx` for a delivery. v0.9.0 counts
  such an answer as a failed attempt. If a receiver of yours redirects, name the final
  URL as the `webhook` before you upgrade
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 a task that has not ended by its
  [absolute deadline](https://github.com/osvaldoandrade/codeq/blob/main/docs/absolute-expiry.md)
  calls its `webhook`, with the new status `EXPIRED`. Today it calls nobody. The body
  of every callback also gets new fields. Before you upgrade, let your receivers accept
  a status and fields that they do not know
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
