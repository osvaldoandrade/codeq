- `GET /metrics` describes the Raft group of every shard as the scraped node
  sees it: `codeq_raft_is_leader`, `codeq_raft_term`,
  `codeq_raft_last_contact_seconds`, `codeq_raft_commit_index`,
  `codeq_raft_applied_index`, `codeq_raft_last_snapshot_age_seconds` and
  `codeq_raft_peers`, each with the label `shard`. They are read at the moment of
  the scrape, so the first one after an election shows the new leader. A server
  without Raft does not have them
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
