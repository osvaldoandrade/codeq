- The server does not start with `allowedClockSkewSeconds` (`ALLOWED_CLOCK_SKEW_SECONDS`)
  or `identityServiceApiKey` (`IDENTITY_SERVICE_API_KEY`), whatever their value. Neither had
  an effect, so nothing changes without them: a token is valid until its `exp` and not
  longer. Delete both before you upgrade; `codeq-server --validate` of v1.0.0 names the
  places. Look into the Secret too that `secrets.existingSecret` of the Helm chart names, if
  you have one. A `clockSkew` inside `producerAuthConfig` or `workerAuthConfig` is ignored,
  as before, and does not stop the server
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Helm chart has no value `config.allowedClockSkewSeconds` and no
  `secrets.identityServiceApiKey`. It refuses values that have one of them, or another value
  that v1.0.0 has removed, and names all that are there. You can have the first one without
  having chosen it: the charts up to v0.9.0 had it, so it is in a copy of their
  `values.yaml`, and `helm upgrade --reuse-values` brings it back. Delete it from your
  values, and give them with `-f`
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- In Go, `config.Config` has no `AllowedClockSkewSeconds` and no `IdentityServiceApiKey`,
  and `jwks.Config` no `ClockSkew`. A program that names one of them does not compile:
  delete what sets it
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
