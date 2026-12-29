// Package audit holds the rules of the trail of administrative actions: which
// action leaves a record, what the record says, and which facts can be in one.
package audit

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Action names what an administrator did, "<object>.<verb>". Clients filter
// the trail by it, so a name that was released keeps its spelling.
type Action string

// The actions that leave a record. docs/audit.md lists them for clients.
var (
	TopicUpsert = declare("topic.upsert")
	TopicDelete = declare("topic.delete")

	SubscriptionUpsert = declare("subscription.upsert")
	SubscriptionDelete = declare("subscription.delete")

	ScheduleUpsert = declare("schedule.upsert")
	ScheduleDelete = declare("schedule.delete")
	ScheduleRun    = declare("schedule.run")
	QueuePause     = declare("queue.pause")
	QueueResume    = declare("queue.resume")
	QueuePurge     = declare("queue.purge")
	TaskRequeue    = declare("task.requeue")
	TaskDelete     = declare("task.delete")
	TaskCancel     = declare("task.cancel")
	TaskCleanup    = declare("task.cleanup")
	DLQRequeue     = declare("dlq.requeue")

	CallbackRedeliver = declare("callback.redeliver")

	ClusterMemberAdd    = declare("cluster.member_add")
	ClusterMemberRemove = declare("cluster.member_remove")
	ClusterTransfer     = declare("cluster.transfer")
	ClusterBackup       = declare("cluster.backup")
)

// actions holds every action in the order they are declared.
var actions []Action

func declare(name string) Action {
	actions = append(actions, Action(name))
	return Action(name)
}

// Actions returns every action, in the order of docs/audit.md.
func Actions() []Action { return slices.Clone(actions) }

// Outcome says what became of an action.
type Outcome string

const (
	// Succeeded says that the action was done.
	Succeeded Outcome = "succeeded"
	// Refused says that a rule of the server refused the action and nothing
	// changed.
	Refused Outcome = "refused"
	// Partial says that an action which takes several steps ended after some of
	// them. The detail counts what they did.
	Partial Outcome = "partial"
	// Unknown says that a write of the action may or may not have been
	// applied. The detail counts what is known to have changed. An action that
	// was announced also has it until it ends.
	Unknown Outcome = "unknown"
)

// Record is one entry of the trail: an administrative action that changed
// something, or that a rule refused.
//
// Every text in it is a constant of the server, or was bounded when it was
// noted. It never holds a payload, a result, a token, a webhook or the message
// of a refusal: the code that acts names each fact by itself (Entry).
type Record struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
	// TenantID is the tenant of the token that acted. Its administrators read
	// the record.
	TenantID string `json:"tenantId"`
	// Actor is the subject of that token.
	Actor  string `json:"actor"`
	Action Action `json:"action"`
	// Target names what the action was for: a topic, a schedule, a task, a
	// command, a callback or a node. It is empty for an action on the whole
	// tenant.
	Target    string  `json:"target"`
	RequestID string  `json:"requestId"`
	Outcome   Outcome `json:"outcome"`
	// Code is the error code that the client got, empty for a success.
	Code string `json:"code,omitempty"`
	// VersionBefore and VersionAfter are the versions of the target. A target
	// that did not exist, or that is gone, has none.
	VersionBefore int64 `json:"versionBefore,omitempty"`
	VersionAfter  int64 `json:"versionAfter,omitempty"`
	// Detail holds the few facts that belong to the action, for example how
	// many tasks it moved: numbers, booleans and short texts.
	Detail map[string]any `json:"detail,omitempty"`
}

// The names of the facts in the detail of a record. docs/audit.md says which
// action has which.
const (
	// DetailCommand is the command of the queue that the action was about.
	DetailCommand = "command"
	// DetailTaskID is the task that a run of a schedule created, or the one whose
	// end a callback tells of.
	DetailTaskID = "taskId"
	// DetailStatus is the status that a task had before it was deleted or
	// cancelled.
	DetailStatus = "status"
	// DetailPaused says whether a schedule is paused after the action.
	DetailPaused = "paused"
	// DetailReason is the text in which the client said why.
	DetailReason = "reason"
	// DetailState is the state whose tasks a purge deleted.
	DetailState = "state"
	// DetailPurged, DetailRequeued and DetailDeleted count the tasks of a bulk
	// action. The first also counts what the deletion of a subscription purges.
	DetailPurged   = "purged"
	DetailRequeued = "requeued"
	DetailDeleted  = "deleted"
	// DetailRemaining says whether a bulk action left tasks for another call.
	DetailRemaining = "remaining"
	// DetailBefore is the cutoff of a cleanup.
	DetailBefore = "before"
	// DetailGroups counts the shard groups in which a change of the cluster has
	// changed something.
	DetailGroups = "groups"
	// DetailRaftAddr is where the others reach a node that is added.
	DetailRaftAddr = "raftAddr"
	// DetailForce says whether a member was removed with force.
	DetailForce = "force"
	// DetailPlanned says that a node goes on without the member when it starts
	// the next time.
	DetailPlanned = "planned"
	// DetailBytes and DetailShards are how much of a backup was sent. A shard counts
	// once all of it was.
	DetailBytes  = "bytes"
	DetailShards = "shards"
)

// Bounds of the texts of a record, in characters. A path and a request ID come
// from the client, and so does the reason that some actions take.
const (
	maxNameLength      = 256
	maxRequestIDLength = 128
	maxTextLength      = 500
)

// ellipsis ends a text that was cut, so nobody takes a part for the whole.
const ellipsis = "…"

// bounded returns text as valid UTF-8 of at most limit characters.
func bounded(text string, limit int) string {
	text = strings.ToValidUTF8(text, string(utf8.RuneError))
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	kept := 0
	for at := range text {
		if kept == limit-1 {
			return text[:at] + ellipsis
		}
		kept++
	}
	return text
}
