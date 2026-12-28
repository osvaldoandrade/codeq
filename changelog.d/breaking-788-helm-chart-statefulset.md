- The Helm chart installs a `StatefulSet` in place of the `Deployment`. It goes on
  with the volume of the release, so the tasks stay, but the old server has to be
  down before the new one starts, and the chart refuses the upgrade until it is.
  Run v0.7.0 first. Then, for a release called `codeq`:

  ```bash
  # Only if you do not have the chart of v0.7.0:
  kubectl annotate pvc codeq-pebble helm.sh/resource-policy=keep
  kubectl scale deployment codeq --replicas=0
  kubectl wait pod --for=delete --selector app.kubernetes.io/instance=codeq --timeout=2m
  helm upgrade codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version 0.8.0 -f my-values.yaml
  ```

  Before that, delete `image.tag`, `autoscaling`, `secrets.enabled` and
  `service.targetPort` from your values, and set `replicaCount: 1`: the chart
  accepts 1, 3 and 5, and a single node does not become a cluster by an upgrade.
  The objects now have the name of the release. The old chart called them `codeq`
  in every release, so if yours has another name, add `fullnameOverride: codeq`.
  The
  [README of the chart](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#moving-from-the-chart-of-v070)
  has the way back too
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
