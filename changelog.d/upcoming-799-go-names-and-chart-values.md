- The Go packages lose in v1.0.0 the names that belong to what it removes:
  `ContentBase64` and `ContentType` of `domain.ArtifactIn`, `LocalArtifactsDir` of
  `config.Config`, `TopicCatalogProtocol` and `ScheduleCatalogProtocol` of
  `config.RaftConfig`, and `config.DefaultIdentityServiceURL`. A program that uses one of
  them does not build with v1.0.0
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Helm chart of v1.0.0 refuses the value `config.localArtifactsDir`, and it mounts no
  volume for artifacts. Delete the value from your own values before you upgrade to it, and
  do not upgrade with `--reuse-values`, which brings it back. If you installed the cluster
  with `persistence.artifacts.enabled: true`, leave that as it is: Kubernetes lets no
  upgrade take the volume away
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
