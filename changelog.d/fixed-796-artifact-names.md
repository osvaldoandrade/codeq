- A result with an inline artifact whose `name` no file can have is refused with
  `400 invalid_request`, and the message says which artifact it is and why. It was
  answered with `500 internal`. That is a name with more than 255 bytes in a part of
  its path, and one that is the directory of another inline artifact of the result,
  such as `logs` next to `logs/out.txt`. A name of more than 3072 bytes in all is
  refused as well, because Linux cannot open a file by so long a path. In a batch of
  results only that result is refused.
  [docs/limits.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/limits.md)
  has the rule ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- Two inline artifacts of a result with the same `name` are one file with the content
  of the last one. They were stored at the same time, so the file could have parts of
  both, or on macOS the answer was `500 internal`
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
