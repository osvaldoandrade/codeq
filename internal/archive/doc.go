// Package archive writes and checks the file that a backup of codeQ is: a tar
// archive with the state of every shard, and a manifest that says what the
// state is and proves that the archive is whole.
//
// # What is in it
//
//	codeq-backup          the version of this format, "1"
//	shard-0.snap.000000   the state of the first shard, in parts of 4 MiB
//	shard-0.snap.000001
//	...
//	shard-1.snap.000000   the state of the second shard
//	...
//	manifest.json         see Manifest
//
// The entries come in this order, and an archive with any other entry is not
// one of this version.
//
// The parts of a shard, one behind the other, are one stream in the format of
// internal/storage/statestream: the same bytes a Raft snapshot of the shard
// holds, every key of the replicated range with its value.
// "cat shard-0.snap.*" puts them together, and the SHA-256 of the result is in
// the manifest.
//
// A shard is not one entry because tar states the length of an entry before its
// content, and nobody knows how long the stream is before the shard has been
// read. Reading it twice would cost the node twice the work, and for minutes
// the client of a large store would get nothing and take the node for dead. A
// part is small enough to wait in memory until its length is known, and it is
// all that the writer ever holds.
//
// # What a backup is a backup of
//
// The node that writes the archive leads every shard, or runs without Raft. For
// each shard it waits until its store holds every write that was committed
// before the backup began, and then takes a Pebble snapshot, a view of the store
// that later writes do not change. All shards are captured this way, one right
// after the other, before the first byte is sent. So:
//
//   - every write that was acknowledged before the request arrived is in the
//     archive;
//   - nothing else is in it than whole, committed writes: a write is one atomic
//     batch, on the leader too, and a batch is in the view or it is not;
//   - each shard is consistent in itself. The views of two shards are some
//     milliseconds apart. The first shard, with the topics and the schedules, is
//     the oldest, so no schedule says about itself that it has created a task
//     which the archive lacks;
//   - it does not matter who leads while the archive is being sent.
//
// The archive holds no Raft log, no vote and nothing else that belongs to one
// node, and no configuration.
//
// # How an incomplete or damaged archive is found
//
// The manifest comes last. An archive that was cut off, by the client, by the
// network or because the node stopped, has none, and Verify says that it is
// incomplete. The manifest has the length and the SHA-256 of every stream, the
// ID and the version of the cluster, and the number of shards. Verify compares
// all of that with what it has read, and it reads the streams entry by entry as
// a restore does. A restore verifies the whole archive before it writes
// anything.
//
// The version comes first, in an entry of its own, so that a later format is
// recognized as such and not taken for a damaged archive.
package archive
