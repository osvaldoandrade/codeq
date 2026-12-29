// Package clusterversion decides which features a cluster may use while its
// nodes run different builds (ADR 0024).
//
// A cluster holds one replicated number, its cluster version: the newest set
// of features that every member can apply. A build declares the versions it
// can run at (Build) and the version each feature needs (the list below). A
// feature that writes a record the previous release does not know asks the
// Gate before it writes, instead of reading a configuration string.
//
// # Adding a feature
//
// Add one line at the end of the list of features, with the cluster version
// of the release that will ship it:
//
//	QueuePolicy = introduce(2, "queue-policy", "a topic's policy is stored and not enforced")
//
// The build supports that version from then on, and a cluster raises itself to
// it once every member runs such a build. Ask where the record is written:
//
//	if !gate.Enabled(clusterversion.QueuePolicy) {
//		// behave as the previous release does
//	}
//
// A package that has no other reason to know about cluster versions takes the
// question as a func() bool, or as the func() error of Gate.Require when the
// answer reaches a client, and the wiring closes over the gate. Tests of that
// package then pass a function of their own.
//
// The feature also gets a row in the table of docs/upgrading.md, where
// operators look it up. A test names the row that is missing.
//
// # One version per release
//
// All features of one minor release share one cluster version, so an operator
// reads and pins one number per release: 1 is what v0.6.x can apply, 2 is
// v0.7.0, 3 is v0.8.0 and so on.
//
// The version of the release in progress is open and gains features. Once the
// release is out the version is closed: clusters are at it, with members that
// do not know what is added later. The test keeps the closed versions with
// their features and says which number a new feature takes. Between two
// releases a cluster must therefore not mix builds of the main branch; only
// releases carry the promise of an upgrade. From v1.0.0 on a release candidate
// carries it too, so it closes the version as a release does.
//
// # Below its version
//
// While the cluster is below the version of a feature, some member may run a
// build that has never heard of it, and that member may be a follower that
// has to apply the feature's records or the next leader that has to serve
// them. So a feature that is not enabled:
//
//   - writes none of its records, on any path;
//   - changes nothing that a client of the previous release relies on: an
//     existing route behaves as it did, and a new route answers 503 with the
//     error of Gate.Require, which says what the cluster is waiting for;
//   - may still be read: a store can hold its records already (a snapshot, a
//     node that lags behind), and a reader accepts both forms.
//
// The third argument of introduce says in a few words what that means for the
// feature. The table of docs/upgrading.md repeats it.
//
// Only a leader writes, so only a leader has to ask. A follower applies what
// it receives. A gate rises at a slightly different moment on every node and
// never falls, so a background job asks on every run, not once at startup.
//
// # Testing a feature
//
// A feature is tested on both sides of its version. A unit test takes
// NewGate(), at which every feature is off, and raises it. An end-to-end test
// starts the server with raft.maxClusterVersion set to the version before the
// feature's: the pin holds back a node without Raft too, so one node is
// enough. make test-upgrade runs the server next to the previous release.
package clusterversion

// Version is a cluster version, or the version a feature needs. A cluster is
// at version 0 while a member runs a release before v0.7.0, which cannot say
// what it supports.
type Version int

// Min is the oldest cluster version this build can run at: the last version
// of the previous minor release, because adjacent minors work together in
// one cluster. When a release raises it, the features at or below it are
// always on, and their lines and their checks can be deleted.
const Min Version = 0

// Feature is a part of codeQ that needs a cluster version. The features are
// the package variables below.
type Feature struct {
	name  string
	since Version
	below string
}

// introduced holds the features in the order they are declared.
var introduced []Feature

// The features, by the cluster version that introduces them. Version 1 is
// v0.6.0, which can apply both catalogs, each behind a configuration key of its
// own. Version 2 is v0.7.0 and version 3 is v0.8.0. All of them are closed.
// Version 4 is v0.9.0 and open.
var (
	TopicCatalog    = introduce(1, "topic-catalog", "topic administration answers 503")
	ScheduleCatalog = introduce(1, "schedule-catalog", "schedule administration answers 503 and no schedule fires")
	FinishedIndex   = introduce(2, "finished-index", "the listings of finished tasks answer 503 and tasks keep no attempt log")
	QueueState      = introduce(2, "queue-state", "pausing, resuming and purging a queue answers 503")
	SchedulesV2     = introduce(2, "schedules-v2", "a manual run, and a schedule that uses a part new in v0.7.0, answer 503; no history is kept")
	DispatchLimits  = introduce(2, "dispatch-limits", "tasks are dispatched without limits, and a topic with `maxDispatchPerSecond` answers 503")
	Cancellation    = introduce(2, "cancellation", "a cancel answers 503")
	QueuePolicy     = introduce(2, "queue-policy", "the policy of a topic is stored and not applied, except absolute expiry, and `retry` and `dlqRetentionSeconds` answer 503")
	ConcurrencyKeys = introduce(2, "concurrency-keys", "a create with a `concurrencyKey`, and a topic with `maxInFlightPerKey` or `ordered`, answer 503")
	AuditTrail      = introduce(3, "audit-trail", "administrative actions are in the log only, and the listing of the trail is empty")
	ScheduleReasons = introduce(3, "schedule-reasons", "the history of a schedule has a refused slot as `missed`, and no `error`")
	ClusterMembers  = introduce(3, "cluster-members", "listing and changing the members, and moving the leadership, answer 503")
	WorkerNames     = introduce(3, "worker-names", "the header `X-Worker-Id` has no effect: over HTTP a worker is the subject of its token")
	ClusterBackup   = introduce(3, "cluster-backup", "the node that leads every shard takes a backup, as at every version, and the others answer 503 with its name")
	WorkerSubSweep  = introduce(4, "worker-subscription-sweep", "what worker subscriptions have stored stays, because a node of v0.8.0 still uses it")
	CallbackOutbox  = introduce(4, "callback-outbox", "callbacks are kept in memory and have the body of v0.8, and `/v1/codeq/admin/callbacks` answers 503")
	Subscriptions   = introduce(4, "topic-subscriptions", "the subscriptions of a topic, and a publish to it, answer 503")
)

// introduce declares a feature: the cluster version that turns it on, its
// name, and what it does while the cluster is below that version.
func introduce(since Version, name, below string) Feature {
	f := Feature{name: name, since: since, below: below}
	introduced = append(introduced, f)
	return f
}

// Name is the stable name of the feature, as logs and errors print it.
func (f Feature) Name() string { return f.name }

// Since is the cluster version that turns the feature on.
func (f Feature) Since() Version { return f.since }

// Below says what the feature does while the cluster is below Since.
func (f Feature) Below() string { return f.below }

// String returns the name.
func (f Feature) String() string { return f.name }

// Features returns every feature of this build, oldest version first.
func Features() []Feature { return append([]Feature(nil), introduced...) }

// Between returns the features that a cluster gains when its version rises
// from one version to another.
func Between(from, to Version) []Feature {
	var gained []Feature
	for _, f := range introduced {
		if f.since > from && f.since <= to {
			gained = append(gained, f)
		}
	}
	return gained
}
