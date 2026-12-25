- The name of an inline artifact (`contentBase64`) has to stay with its result. A
  result with any other name, such as `../log.txt` or an empty one, is refused with
  `400 invalid_request`. The name of a linked artifact (`url`) is free
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
