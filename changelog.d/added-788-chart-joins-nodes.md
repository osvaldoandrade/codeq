- A cluster that the Helm chart installed can go from three nodes to five and back
  while it works. A node that a higher `replicaCount` adds waits until
  `codeq cluster add` makes it a member, and Helm prints the command with its
  addresses. The
  [README of the chart](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#scaling-a-cluster)
  has the steps
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
