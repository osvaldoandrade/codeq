- A task created under the ID of a task that was deleted while it waited is
  delivered once, by its own queue and not before its own delay ends. With
  another command it used to go to a worker of the old command, and the workers
  of its own command never got it. With the same command it was still counted as
  ready after its claim, until a restart or a change of leader
  ([#839](https://github.com/osvaldoandrade/codeq/issues/839)).
- The first claim after many waiting tasks were deleted gets the next task. A
  claim used to spend its inspection limit or its batch size on the deleted
  ones, so a client that polls got empty answers while a task was ready: about
  a hundred after 20,000 deletions, and more with batch claims
  ([#839](https://github.com/osvaldoandrade/codeq/issues/839)).
