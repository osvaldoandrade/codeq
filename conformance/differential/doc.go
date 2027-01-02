// Package differential compares two servers. A seed becomes a sequence of requests, both
// servers get the same sequence, and everything that they answer and everything that they
// have stored has to be the same. So it finds what no test has thought of: a field in
// another order, a limit that is off by one, an index entry that stays behind.
//
// One server is the reference, and is right by definition. It is the Go server of this
// repository, which is built for the test. The other one is the server under test. Without
// any variable both are the Go server, and a difference is a mistake in this package, or a
// place where the server lets chance decide.
//
//	go test ./conformance/differential/
//	CODEQ_SERVER_BIN=target/release/codeq-server go test ./conformance/differential/
//
// A relative path in a variable begins at the root of the repository.
//
// # Long runs
//
// A run without variables is for every change, and has to end within two minutes in CI. So it
// has one block of twenty sequences for each setting, two timed ones, and nothing with the
// servers that sync every write, whose first seed is 100. All the rest belongs into a run that
// somebody starts, or that runs at night. A number of sequences from SequencesVariable makes a
// run longer, and another seed in SeedVariable gives other sequences, so that parts of a run can
// go to several machines.
//
// Ten thousand sequences take ten to twenty-five minutes with the two pairs of servers, two
// thousand over shards or over streams two to six, and sixty timed ones about ten:
//
//	CODEQ_DIFFERENTIAL_SEQUENCES=10000 CODEQ_DIFFERENTIAL_SHARDED=2000 \
//	    CODEQ_DIFFERENTIAL_STREAMED=2000 CODEQ_DIFFERENTIAL_TIMED=60 \
//	    go test -timeout 90m ./conformance/differential/
//
// Everything that a run writes is in one directory for temporary files, with the number of its
// process in the name. It may have at most 1 GiB there. The data of a pair goes when its servers
// have ended, and the directory of a run that was killed goes when the next one starts.
//
// # A difference
//
// The first thing is a file with all that is known: the sequence, the steps with both answers,
// both stores and both logs. It stays when the run is over, also if the difference never comes
// back. ReportsVariable names the directory for these files.
//
// Then the test takes steps away for as long as the servers still differ in the same way, and
// prints what is left: the steps with both answers, a curl command for each of them, and
// the sequence as JSON. ReplayVariable names a file that begins with such JSON for TestReplay,
// as the file about a difference does:
//
//	CODEQ_DIFFERENTIAL_REPLAY=sequence.json go test -v -run TestReplay ./conformance/differential/
//
// # How a run works
//
// Every run has two tenants of its own, so that it finds nothing of the runs before it. The
// steps go out one after the other, each to both servers at the same time. After the last
// one both servers give a backup, and the entries that the run has changed are compared one
// by one, also those of a kind that nobody here knows.
//
// In most sequences nothing happens by itself: every delay and every lease ends long after
// the servers have. A step starts only when enough of the second is left, and a run in which
// a server has seen two seconds during one step is done again. So whole seconds can be
// compared without any tolerance. The sequences of TestTimed are made for leases, retries,
// schedules and deadlines. They let time pass between their rounds, and a round begins when
// both servers have taken back every task whose lease has run out.
//
// A server that ends without being asked is an error, and no server outlives the test, also
// when that is killed.
//
// # Several shards
//
// TestShards has servers with two shards and with four. They have to agree on the shard of every
// task, because it is part of the format of a store.
//
// The Go server leaves these things to chance, so the test does not compare them, and no client
// can rely on them:
//
//   - The shard at which a claim begins. One counter for all callers moves it on by one with
//     every look for a task, and a claim that waits looks more than once. So chance also decides
//     which tasks get the last places that a limit of the queue leaves. The test brings the
//     reference to the shard at which the server under test has found its first task.
//   - The shard of a task or a message whose ID the server makes, if no concurrency key,
//     idempotency key or deduplication key chooses it. (A message cannot have a concurrency key
//     here.) The place in claims, lists, purges and requeues follows from the shard. The
//     sequences give such a task or message an ID.
//   - The order of two tasks on different shards, as far as it is more than the order of the
//     shards. Each shard has its own sequence numbers, and a priority counts only within one: a
//     claim can hand out priority 0 from one shard and leave priority 9 on the next. The test
//     compares the sequence numbers of each shard by themselves.
//   - Which shard stores its part of a batch first. They do it side by side, for creates and
//     for results. The test sends nothing else until the batch is answered.
//   - Which shard first brings back a delayed task that is due, or one whose lease has ended.
//     Each has its own loop for that. No timed sequence runs on several shards.
//
// All the rest is the same every time, and is compared:
//
//   - A claim goes on from the shard where it began to the next one, in a circle, until it has
//     as many tasks as it wants. In each shard it looks into all its queues.
//   - Lists of waiting, delayed and claimed tasks and of dead letters, and their cursors, go
//     through the shards from the first to the last. So do purges and requeues, which stop in the
//     middle of a shard when they have reached their limit.
//   - Lists of finished tasks are one list over all shards: the last second first, and within a
//     second the IDs backwards.
//   - The limits of a queue and of a tenant count over all shards, and so do the numbers of a
//     queue and its pause.
//   - A dead letter stays on the shard of the task that it is made of.
//   - The tasks of schedules go to the first shard.
//
// # Streams
//
// In TestStreams producers and workers use the gRPC streams, through the Go clients as they are.
// The sequences are of the same kind as the others. What a client has no call for goes over
// HTTP, and so do claims on servers with several shards. Each claim is a worker client with
// as many handlers as the claim wants tasks. The handlers return when the sequence says so.
//
// # What is not compared
//
// Two right servers differ in what they choose by themselves. These rules let that pass, and
// nothing else. Each of them can hide something:
//
//   - IDs. An ID of one server gets the ID that stands in the same place of the other server
//     as its twin, in every answer and in the store, for the whole run. Both have to be UUIDs
//     of the same version. Hidden: bits of an ID that are wrong but of the right version,
//     such as a UUIDv7 with a wrong time. The order of the IDs of two tasks shows in listings.
//   - Times with a fraction. Two times are the same if each was on the clock of its server
//     during the same step. Hidden: which of several readings of the clock within one step
//     goes into which field. Zone and form have to be the same, but not the number of digits.
//     A time in whole milliseconds can lie before its step, and only its second is compared.
//   - Times in whole seconds. They have to be equal, except in TestTimed, where three seconds
//     may lie between them if no step has caused them. Hidden there: a timer that is up to
//     three seconds late.
//   - Sequence numbers of the queues. They have to put the tasks of a shard in the same order.
//     Hidden: gaps.
//   - The shard at which a claim begins, if there are several. The reference is moved on to the
//     shard that the first task of the server under test is from, and then the whole answer
//     has to be the same. Hidden: a server whose claims always begin at the same shard.
//   - The number of parked tasks of a queue, with several shards or over streams, because it
//     depends on how often and where the claims before have looked. Hidden: a wrong number
//     there. On one shard and over HTTP it is compared.
//   - The order in which the tasks of one claim reach their handlers over a stream. Hidden: a
//     server that sends them in another order than that of their priorities. That it takes the
//     right ones is compared.
//   - Cursors. Two cursors are compared by the key in them. Hidden: nothing, as long as a
//     cursor has a key of the store in it, which both servers need to go on after a change
//     from one to the other.
//   - The ID of an event, which begins with a hash of times. Hidden: how the hash is made.
//     The task in the ID is compared.
//   - Headers that say how an answer travels: Date, Content-Length, Transfer-Encoding and
//     Connection. Hidden: a wrong Date, and an answer in chunks where the other has a length.
//   - The words behind "invalid body: ", which are those of a JSON library (ADR 0032). Hidden:
//     a wrong reason. That the body is blamed is compared, and so are status and code.
//   - The order of the names in the metadata and the result of a stored task. The Go server
//     writes a map in an order that changes from one write to the next. Hidden: that order in
//     the store. The answers sort the names, and have to.
//   - The order in which the callbacks of several events arrive. Hidden: whether a server
//     tells of a later event first. The events of a task and the attempts to tell of each of
//     them have to be the same. The signature is checked and not compared, because the two
//     servers have different secrets: that says who has sent a callback.
//   - The audit records of the operator who takes the backups. Hidden: a mistake in these.
//   - Runs that a change of the second has torn apart, in which the steps of a round took too
//     long, or during which the clock of the machine was set. They are done again. If more
//     than one in twenty fails eight times, and more than one in all, the test fails. Hidden:
//     a server that is always too slow for a step looks like a busy machine.
//
// # What the sequences leave out
//
// A cluster, tokens that are bound to one topic, and the other settings than those in profile.go
// are not compared. With several shards there are no tasks that go to a random one, and with
// shards or streams no timed sequences. Over the streams the clients leave before a restart, so
// that nobody sees how they come back after a lost connection. Nor is the walk
// over the store that a server does every thirty seconds, in which it applies the retention
// and forgets idempotency keys: a pair of servers is replaced before it comes. The refusal of
// new tasks on a full disk is off, because the disk is that of the machine. Where the Go server
// lets chance decide, the generator stays away: see grave and shaky in generate_tasks.go, and
// everyThree in generate_timed.go.
package differential

// The environment variables of the tests, next to CODEQ_SERVER_BIN for the server under test
// and ReferenceVariable.
const (
	// SequencesVariable says how many sequences TestSequences runs.
	SequencesVariable = "CODEQ_DIFFERENTIAL_SEQUENCES"
	// TimedVariable says how many sequences TestTimed runs.
	TimedVariable = "CODEQ_DIFFERENTIAL_TIMED"
	// ShardedVariable says how many sequences TestShards runs.
	ShardedVariable = "CODEQ_DIFFERENTIAL_SHARDED"
	// StreamedVariable says how many sequences TestStreams runs.
	StreamedVariable = "CODEQ_DIFFERENTIAL_STREAMED"
	// SeedVariable is the first seed.
	SeedVariable = "CODEQ_DIFFERENTIAL_SEED"
	// FailuresVariable says after how many kinds of differences a test stops.
	FailuresVariable = "CODEQ_DIFFERENTIAL_FAILURES"
	// ReportsVariable names the directory for a file about each difference. Without it, it is
	// codeq-differences in the directory for temporary files.
	ReportsVariable = "CODEQ_DIFFERENTIAL_REPORTS"
	// ReplayVariable names a file with a sequence for TestReplay.
	ReplayVariable = "CODEQ_DIFFERENTIAL_REPLAY"
)
