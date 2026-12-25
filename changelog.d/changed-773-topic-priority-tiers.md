- As announced in v0.6.0, a create whose priority is not in the `priorityTiers`
  of the topic answers `400 invalid_request`. A create without a priority has
  priority 0, so it is refused where 0 is not a tier: let the producer name a
  priority, or add 0 to the tiers
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- A `PUT` of a topic refuses 10 in `priorityTiers` with `422 validation_failed`,
  because tasks have priorities from 0 to 9. A topic that is stored with 10
  keeps working, and its 10 is read as 9
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- A `PUT` of a schedule whose priority the topic of its command does not allow
  answers `422 validation_failed`. A schedule that is stored already goes on
  firing with its priority
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
