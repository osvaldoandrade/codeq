- Numbers in the payload and in the result of a task keep all their digits. A
  create over HTTP, and a result over HTTP or on the worker stream, turned them
  into doubles. That changed whole numbers above 2^53, such as IDs of 64 bits,
  without an error: a worker got `1234567890123456800` in place of
  `1234567890123456789`. Now everybody gets the number as it was written, `1.10`
  included, and `codeq task create --payload` sends it that way. Tasks and results
  that are stored already stay as they are. A result with a number that no double
  can hold, such as `1e400`, is still refused with `invalid_request`; in a batch
  that is now the answer for this item only
  ([#870](https://github.com/osvaldoandrade/codeq/issues/870)).
