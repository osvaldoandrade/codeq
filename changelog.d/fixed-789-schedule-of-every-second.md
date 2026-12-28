- A schedule with `@every 1s` does not skip slots any more. The server looked for due
  schedules once a second, but at any time within it, and could find two slots at
  once, of which only one fires. It now looks right after each full second, so every
  schedule fires up to a second earlier than before
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
