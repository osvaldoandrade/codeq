# Kubernetes Deployment

The codeQ server is installed with its [Helm chart](../../helm/codeq/README.md), as
a single node or as a Raft cluster of three or five. `codeq install` asks a few
questions and writes the values for it:

```bash
codeq install --target kubernetes --size medium
```
