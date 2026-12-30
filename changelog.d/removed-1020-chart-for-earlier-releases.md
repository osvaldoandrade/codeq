- The Helm chart installs and upgrades releases of this chart only. It no longer moves a
  release of the chart of v0.7.0, which was a Deployment, and the section of its README
  about that is gone. Install this chart as a new release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The value `persistence.artifacts` is gone, and the chart makes no volume for artifacts.
  Kubernetes refuses an upgrade of a cluster whose StatefulSet has that volume, so such a
  cluster stays on the chart that installed it. The claims `codeq-artifacts` and
  `artifacts-<pod>` are yours to delete
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The chart no longer names the values that earlier charts had. `raft.bootstrap`,
  `raft.restored`, `autoscaling` and `secrets.identityServiceApiKey` are ignored, as Helm
  ignores any value that a chart does not use. A setting under `config` that the server
  does not know, such as `config.allowProducerAsWorker`, `config.localArtifactsDir` or
  `config.subscriptionMinIntervalSeconds`, goes into its configuration file, and the
  server does not start with it: the pod is not ready, and its log names the key. The
  chart also says nothing any more about values that `helm upgrade --reuse-values` took
  from an older chart. Give your own values with `-f`, and check them with
  `helm template` and `codeq-server --validate` before you install
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
