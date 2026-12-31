- `bindAddr` (`BIND_ADDR`) is the address of the HTTP listener, which had a port and
  no address of its own. Without it the server listens on every interface of its
  machine, as before. `bindAddr: 127.0.0.1` keeps a server that you try out to your own
  machine, and another address of the machine keeps the API on one interface. The value
  is an IP address or a host name, without a port. Leave it out in a container: the
  Compose files do, and the Helm chart refuses `config.bindAddr`, because the probes,
  the Services and the other nodes reach a pod at its own address.
  [The HTTP listener](https://github.com/osvaldoandrade/codeq/blob/main/deploy/config/README.md#the-http-listener)
  says who has to reach the listener, in a cluster too
  ([#1017](https://github.com/osvaldoandrade/codeq/issues/1017)).
