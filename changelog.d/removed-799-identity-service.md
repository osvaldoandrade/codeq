- The server has no identity service built in. Up to v0.9.0 a configuration that named none
  took the keys for the tokens of producers from `http://api.codecompany.ai`, and so did
  the Helm chart. Now the server does not start with such a configuration: it says
  `identityServiceUrl is required` before it opens its store, and the chart refuses it
  before Helm changes anything. This concerns you if v0.9.0 logs
  `identityServiceUrl is the built-in default` when it starts and you have not named
  another `producerAuthProvider`, such as `static`. Set `identityServiceUrl`, or
  `identityJwksUrl` and `identityIssuer`, to your identity provider. With
  `identityJwksUrl` alone the issuer still came from the built-in service, so set both. If
  your tokens do come from `http://api.codecompany.ai`, name it, and nothing changes
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- In Go, the constant `config.DefaultIdentityServiceURL` is gone. A program that installs a
  validator of its own with `server.WithProducerValidator` needs no identity settings, as
  before
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
