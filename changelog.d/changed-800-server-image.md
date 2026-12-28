- The image tag `latest` is the highest final version. A fix for an older minor
  release gets the tags of its version and does not become `latest`
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- The server image is a third of its size. It had two more copies of the server
  as placeholders in its data directories, and each new volume got one of them
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
