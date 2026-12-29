- Two settings have no effect, and v1.0.0 does not start with them:
  `allowedClockSkewSeconds` (`ALLOWED_CLOCK_SKEW_SECONDS`) and `identityServiceApiKey`
  (`IDENTITY_SERVICE_API_KEY`, and `secrets.identityServiceApiKey` in the values of the Helm
  chart). A token is valid until its `exp` and not longer, whatever the first one says.
  Delete both from your configuration before you upgrade to v1.0.0
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Go package `pkg/domain` loses in v1.0.0 what only the server itself could use:
  `WithConcurrency`, `WithMaxDeferrals`, `WithTaskExpiry`, `WithTaskMetadata`,
  `WithTaskTraceContext`, `RequestedConcurrency`, `RequestedMaxDeferrals`,
  `RequestedTaskExpiry`, `RequestedTaskMetadata` and `TaskTraceContext`. The constants
  `CmdGenerateMaster` and `CmdGenerateCreative` go too: write the name of the command in
  their place. `config.Config` loses the fields of the two settings above, and
  `jwks.Config` loses `ClockSkew`, which has no effect
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
