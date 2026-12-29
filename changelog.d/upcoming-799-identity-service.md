- From v1.0.0 the server has no identity service built in. Today a configuration that
  names none takes the keys for the tokens of producers from `http://api.codecompany.ai`,
  and so does the Helm chart. The server says so when it starts:
  `identityServiceUrl is the built-in default`. If yours says that, and you have not named
  another `producerAuthProvider`, set `identityServiceUrl`, or `identityJwksUrl` together
  with `identityIssuer`, before you upgrade
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
