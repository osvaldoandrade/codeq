# Kubernetes Deployment

The codeQ server is installed with its [Helm chart](../../helm/codeq/README.md), as
a single node or as a Raft cluster of three or five. `codeq install` asks a few
questions and writes the values for it:

```bash
codeq install --target kubernetes --size medium
```

The sizes `medium` and `large` are clusters. Their values say that the nodes
replicate in plaintext (`config.raft.allowInsecure: true`), and the command warns
about it: decide whether that is meant, or give the nodes
[certificates](../../helm/codeq/README.md#tls).
