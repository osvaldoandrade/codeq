- `codeq auth login` sends the API key of the identity service in the header `X-API-Key`,
  and the URLs of the login and of the token exchange have no query. The key was in the
  query of both, as `?key=`. Tikti refuses a request with `key` in its query, whatever its
  headers say, so a login without `--login-url` and `--exchange-url` failed with `401`,
  "Invalid or missing API key". A key in a URL also ends up in access logs
  ([#1028](https://github.com/osvaldoandrade/codeq/issues/1028)).
- A profile keeps the URLs of its login and of its exchange, and one that was saved with
  the key in them still sends it there. `codeq auth show` prints such a profile with
  `?key={{apiKey}}` in `Login URL` or `Exchange URL`. Set it up again with
  `codeq auth login --login-url '{{iamBaseUrl}}/signInWithPassword' --header 'X-API-Key: {{apiKey}}' --exchange-url '{{iamBaseUrl}}/token/exchange' --exchange-header 'X-API-Key: {{apiKey}}'`,
  which logs in and keeps these settings
  ([#1028](https://github.com/osvaldoandrade/codeq/issues/1028)).
- The value of a header of `--header` and `--exchange-header` takes `{{apiKey}}` and
  `{{iamBaseUrl}}`, as a URL does, and the one of `--header` takes `{{email}}` and
  `{{password}}` too. A profile for another identity service has the key where that
  service wants it: a request to a URL of `--login-url` or `--exchange-url` has the key
  where its URL, a header or the body names it, and nowhere else. `codeq auth show` prints
  the headers of the two requests, as `Login Headers` and `Exchange Headers`, with `****`
  for a value that somebody has put in one
  ([#1028](https://github.com/osvaldoandrade/codeq/issues/1028)).
