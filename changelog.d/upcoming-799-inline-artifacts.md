- From v1.0.0 a result no longer takes the content of a file: an entry of `artifacts`
  with `contentBase64` gets `400 invalid_request`. Today the server writes the content to
  the disk of the node that takes the result, and it has no route to read it back. Before
  you upgrade, let your workers put files into a storage of your own and send the `url` of
  each one with the result. That works with this release too and stays as it is. v1.0.0
  does not start with `localArtifactsDir` (`LOCAL_ARTIFACTS_DIR`) either, and it does not
  delete what is in that directory
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
