- The Helm chart keeps its volume claims when a release is uninstalled, and when
  a later chart no longer has them. Until now `helm uninstall` deleted the claim
  with the tasks. To get rid of the data, delete the claims yourself; the README
  of the chart has the command. Upgrade to this chart before you upgrade to the
  one of v0.8.0, which deploys codeQ differently
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
