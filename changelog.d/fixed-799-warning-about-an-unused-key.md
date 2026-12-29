- The server no longer warns at every start that `identityServiceApiKey` is not set.
  Nothing uses that setting, so nothing is missing without it. Now it warns when the
  setting is there, and when `allowedClockSkewSeconds` is anything but 60: neither of the
  two has an effect ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
