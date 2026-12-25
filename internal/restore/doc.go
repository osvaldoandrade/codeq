// Package restore writes the data directory of one node from a backup archive.
//
// It runs offline, on a directory that no server uses. The node that starts with
// the directory serves the state of the archive, without Raft or as the first
// member of a new cluster; the other members are added to it and get the state
// from it. So a backup of one node can become a cluster and the other way round.
//
// # A new cluster
//
// What starts from an archive is a new cluster, with an ID of its own. The
// members of the old one may still run, or come back later with their volumes.
// They have the same names and addresses, and a log and tasks of their own, so
// nothing but the ID keeps them apart. Everything in the replicated state that
// describes the cluster, its ID and its members, is left out for the same reason
// (pebble.DescribesCluster): the new cluster has one member and gets to know the
// others when they are added. Everything else comes back as it was.
//
// # What is written, and in which order
//
//  1. The archive is verified from the first byte to the last, and the
//     directory has to be empty. Nothing is written if either is refused.
//  2. The file codeq-restore.incomplete is created in the directory and synced.
//  3. For each shard, a store is created and filled with the entries of the
//     archive, without those that describe the old cluster. The first shard gets
//     the cluster record with the new ID and the version of the archive. The
//     marker of the store says that its state is from a backup
//     (datadir.Restored). Then the store is synced and closed.
//  4. The file codeq-restore.incomplete is removed.
//
// While that file is there, no server starts with the directory. A restore that
// is killed at any point leaves either an empty directory (before 2), a finished
// one (after 4), or one with the file in it. The same command can then be run
// again: the file proves that everything next to it is the work of a restore,
// which removes it and begins again. A second file, codeq-restore.lock, is
// locked while a restore runs, so that another one does not remove what the
// first is writing.
//
// # What a restore does not do
//
// It writes nothing of Raft. A cluster has to begin with a member, and a member
// is an ID and an address: the command knows neither, the server reads both
// from its configuration. What the first start with Raft does, and why a store
// that was filled like this must not simply start, is described in
// internal/raft (restored.go).
//
// A release that has never heard of restored directories would simply start. So
// the marker names a data format that no earlier release knows
// (datadir.RestoredFormatVersion), and they refuse it. The start that puts the
// state into a Raft log puts the format back too. A node without Raft has no log
// and keeps the mark: it may become the first member of a cluster at any later
// start, and its state has to enter the log then.
package restore
