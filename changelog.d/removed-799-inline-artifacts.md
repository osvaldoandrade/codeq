- A result no longer takes the content of a file. An entry of `artifacts` with
  `contentBase64` gets `400 invalid_request` from `POST /v1/codeq/tasks/{id}/result`, and
  `POST /v1/codeq/tasks/batch/results` refuses that item and takes the others. The worker
  keeps the task and can send the result again. This concerns you if one of your workers
  sends that field. Before you upgrade, let it put the file into a storage of your own and
  send the `url` of the file instead, which v0.9.0 takes too. An entry with a `url` and
  its `name` works as before, and `contentType`, which the server never used, is ignored
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The server does not start with `localArtifactsDir` (`LOCAL_ARTIFACTS_DIR`), whatever its
  value. You can have it without having chosen it: up to v0.9.0 the Compose files and what
  `codeq install --target docker` writes had the variable. Delete it when you upgrade, not
  before: v0.9.0 still stores files there. `codeq-server --validate` of v1.0.0 names the
  place. The server deletes nothing in that directory. A result from before keeps its
  `file://` URLs, and each file stays on the node that took the result
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Helm chart has no value `config.localArtifactsDir` and mounts no volume for
  artifacts. It refuses values that have the first, which is what `helm upgrade
  --reuse-values` makes of a release of an older chart: give your own values with `-f`. If
  you have set `persistence.artifacts.enabled`, the claims stay and nothing uses them. In a
  cluster, which `codeq install --size medium` and `large` made with it, leave it and its
  size in your values, because Kubernetes lets no upgrade take a volume away from the nodes
  ([how to get rid of it](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#volumes-for-artifacts),
  [#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- In Go, `domain.ArtifactIn` has no `ContentBase64` and no `ContentType`, and
  `config.Config` no `LocalArtifactsDir`. A program that names one of them does not
  compile: delete what uses it
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
