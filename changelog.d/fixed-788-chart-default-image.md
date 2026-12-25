- The Helm chart works with its default values: it runs the server of its own
  release. It asked for the image `0.1.0`, which does not exist, unless you set
  `image.tag`
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
