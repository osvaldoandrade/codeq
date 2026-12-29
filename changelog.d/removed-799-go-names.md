- The Go package `pkg/domain` has lost what only the server itself could use. A program that
  names one of these does not compile with this release
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)):
  - `WithConcurrency`, `WithMaxDeferrals`, `WithTaskExpiry`, `WithTaskMetadata`,
    `WithTaskTraceContext`, `RequestedConcurrency`, `RequestedMaxDeferrals`,
    `RequestedTaskExpiry`, `RequestedTaskMetadata` and `TaskTraceContext`. They had no
    effect outside the server. Delete the call, and set the field of
    `producerclient.CreateRequest` that has the same purpose.
  - The constants `CmdGenerateMaster` and `CmdGenerateCreative`. Write `"GENERATE_MASTER"`
    and `"GENERATE_CREATIVE"` in their place. The queues with these names are like any
    other, and nothing changes for them.
