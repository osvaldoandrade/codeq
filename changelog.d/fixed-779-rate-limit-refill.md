- A rate limit no longer forgets what a client has used up when the client is
  quiet for ten minutes. A limit that takes longer than that to refill gave it the
  whole `burstSize` again
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
