package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Error is a failure of the API. Code says which failure it is and is part of
// the contract: a code keeps its spelling, its meaning and, on HTTP, its
// status. Message says it in words for people and may change in any release.
//
// An Error is also the body of every HTTP response that is not a success, and
// decodes from it:
//
//	{"error": "task_not_found", "message": "no such task"}
//
// The variables below are one value per code. errors.Is matches them by code,
// so it recognizes a failure whatever its message says:
//
//	if errors.Is(err, domain.ErrTaskNotFound) { ... }
//
// Any other *Error is matched by identity, as errors.Is does by default.
type Error struct {
	Code    string `json:"error"`
	Message string `json:"message"`

	// RetryAfter is how long the server asks to wait before the request is
	// sent again. It is zero when the server did not say. The function
	// RetryAfter also knows which failures may be repeated.
	RetryAfter time.Duration `json:"-"`

	// RequestID is the ID of the HTTP request that failed, which the server
	// has in its log and in the audit trail. It comes from the header
	// X-Request-Id, and is empty for an error of a stream.
	RequestID string `json:"-"`

	// perCode marks the one value per code that stands for the code itself.
	perCode bool
}

// Error returns the code and the message: "task_not_found: no such task".
func (e *Error) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// Is makes errors.Is(err, ErrTaskNotFound) hold for every Error with the code
// of ErrTaskNotFound.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.perCode && t.Code == e.Code
}

// Withf returns an Error with the code of e and a message of its own, for a
// failure that can say more than the message of the code does.
func (e *Error) Withf(format string, args ...any) *Error {
	return &Error{Code: e.Code, Message: fmt.Sprintf(format, args...)}
}

// AsError returns what a client is told about err: the *Error in its chain,
// or ErrInternal when there is none, so the text of any other error stays in
// the server. nil gives nil.
//
// One request can fail twice, for example a claim whose commit fails and
// whose cleanup then fails too. When either failure leaves the outcome
// unknown, AsError returns ErrOutcomeUnknown: it is the one that decides
// whether the request may be repeated.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		return ErrOutcomeUnknown
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return ErrInternal
}

// CodeOf returns the code of any error: that of AsError(err), "internal" for
// an error without a code and "" for nil.
func CodeOf(err error) string {
	if e := AsError(err); e != nil {
		return e.Code
	}
	return ""
}

// ErrorCodes returns every code of the API, in the order of docs/errors.md.
func ErrorCodes() []string {
	codes := make([]string, len(perCode))
	for i, e := range perCode {
		codes[i] = e.Code
	}
	return codes
}

// perCode holds the value of every code in the order they are declared.
var perCode []*Error

// newCode declares a code. Every code of the API is declared once, below.
func newCode(code, message string) *Error {
	e := &Error{Code: code, Message: message, perCode: true}
	perCode = append(perCode, e)
	return e
}

// The codes of the API. docs/errors.md is the table for clients: when each
// one is answered, with which HTTP status, and what to do about it.
var (
	// ErrInvalidRequest: the request itself is wrong. Repeating it unchanged
	// fails again.
	ErrInvalidRequest = newCode("invalid_request", "the request is not valid")

	// ErrUnauthorized: the request carries no token, or one that is not valid.
	ErrUnauthorized = newCode("unauthorized", "the request carries no valid token")

	// ErrForbidden: the token is valid and does not allow the request.
	ErrForbidden = newCode("forbidden", "the token does not allow this request")
	// ErrBindingScopeDenied: the binding carried by the token is not valid.
	ErrBindingScopeDenied = newCode("binding_scope_denied", "the binding of the token is not valid")
	// ErrRouteNotAllowed: the binding of the token does not cover the route.
	ErrRouteNotAllowed = newCode("route_not_allowed", "the binding of the token does not cover this route")
	// ErrEventTypeNotAllowed: the token does not cover the command.
	ErrEventTypeNotAllowed = newCode("event_type_not_allowed", "the token does not cover this command")
	// ErrWebhookNotAllowed: a binding-scoped token may not set a webhook.
	ErrWebhookNotAllowed = newCode("webhook_not_allowed", "a binding-scoped token may not set a webhook")
	// ErrNotLeaseOwner: the caller does not hold the lease of the task.
	ErrNotLeaseOwner = newCode("not_lease_owner", "the caller does not hold the lease of this task")
	// ErrBatchRefused: the item was not looked at, because another item of
	// its batch was refused. Only the producer stream answers it.
	ErrBatchRefused = newCode("batch_refused", "another item of the batch was refused, so none of it was created")

	// ErrNotFound: no such route, topic or schedule, or the task has no result
	// yet.
	ErrNotFound = newCode("not_found", "not found")
	// ErrTaskNotFound: the tenant of the caller has no such task.
	ErrTaskNotFound = newCode("task_not_found", "no such task")

	// ErrTaskInProgress: a worker holds the task, so it cannot be deleted.
	ErrTaskInProgress = newCode("task_in_progress", "a worker holds this task")
	// ErrTaskNotInProgress: no worker holds the task: it waits to be claimed,
	// or it is finished.
	ErrTaskNotInProgress = newCode("task_not_in_progress", "this task is not in progress")
	// ErrTaskAlreadyFinished: the task ended before the request reached it.
	ErrTaskAlreadyFinished = newCode("task_already_finished", "this task has already finished")
	// ErrCancelNotRequested: a result says that the task was cancelled, and
	// nobody has asked for that.
	ErrCancelNotRequested = newCode("cancel_not_requested", "nobody has asked to cancel this task, so its result cannot be CANCELLED")
	// ErrTaskNotInDLQ: the task is not dead-lettered, so it cannot be
	// requeued: its status is not FAILED, or a server older than v0.6.0
	// failed it through a result.
	ErrTaskNotInDLQ = newCode("task_not_in_dlq", "this task is not in the dead-letter queue")
	// ErrIdempotencyConflict: the idempotency key names a task the caller may
	// not see. The caller gets neither the task nor its ID.
	ErrIdempotencyConflict = newCode("idempotency_conflict", "the idempotency key is taken")
	// ErrTaskIDConflict: the task ID names a task the caller may not see, or
	// one with another content where an ID can be used once. The caller gets
	// neither the task nor its data.
	ErrTaskIDConflict = newCode("task_id_conflict", "the task ID is taken")
	// ErrTopicInUse: the topic still has subscriptions, or holds tasks that
	// depend on its policy.
	ErrTopicInUse = newCode("topic_in_use", "the topic still has subscriptions, or tasks that depend on its policy")
	// ErrSubscriptionInUse: tasks still wait in the queue of the subscription.
	ErrSubscriptionInUse = newCode("subscription_in_use", "tasks still wait in the subscription")
	// ErrMemberRefused: the node cannot take the part in the cluster that the
	// request gives it.
	ErrMemberRefused = newCode("member_refused", "the node cannot be a member of this cluster as the request describes it")
	// ErrQuorumAtRisk: too few members would be left, or are up to date, for
	// the change.
	ErrQuorumAtRisk = newCode("quorum_at_risk", "the change would leave the cluster without enough members to go on")
	// ErrBackupInProgress: the node takes one backup at a time.
	ErrBackupInProgress = newCode("backup_in_progress", "this node is taking a backup already, and it takes one at a time")
	// ErrLeadershipSplit: the request needs one node that leads every shard.
	ErrLeadershipSplit = newCode("leadership_split", "the shards are led by different nodes, and the request needs one that leads them all")

	// ErrTaskExpired: a create names a deadline that has passed, or a task
	// that expired. A task past its deadline is task_not_found everywhere
	// else.
	ErrTaskExpired = newCode("task_expired", "the deadline of this task has passed")

	// ErrPayloadTooLarge: the body or the stream message is over its limit.
	ErrPayloadTooLarge = newCode("payload_too_large", "the request body is too large")

	// ErrValidationFailed: a field of a topic or of a schedule breaks its
	// rules.
	ErrValidationFailed = newCode("validation_failed", "a field is not valid")

	// ErrRateLimited: the caller sends more requests than it may.
	ErrRateLimited = newCode("rate_limited", "too many requests")
	// ErrQueueFull: the queue holds as many waiting tasks as it may
	// (limits.maxQueuedPerQueue). It refuses new tasks only: a task that is
	// there already goes back to its queue however full that is.
	ErrQueueFull = newCode("queue_full", "the queue holds as many waiting tasks as it may")
	// ErrQuotaExceeded: the tenant has as many schedules, topics or
	// subscriptions as it may. It refuses new ones only.
	ErrQuotaExceeded = newCode("quota_exceeded", "the tenant has as many of these as it may")
	// ErrStorageCapacity: the data volume of the node is above its admission
	// threshold. It refuses new tasks and backups only: claims, lease renewals,
	// results, deletions, cleanup and replication go on, so the queue can drain
	// and compaction can reclaim the space.
	ErrStorageCapacity = newCode("storage_capacity", "the data volume is above its admission threshold; new tasks are refused while existing ones drain")
	// ErrAbsoluteExpiryCapacity: the budget for tasks with an absolute
	// deadline is used up. It never blocks the cleanup that frees it.
	ErrAbsoluteExpiryCapacity = newCode("absolute_expiry_capacity", "the metadata budget for tasks with a deadline is used up; review the configured budget per shard and the health of the cleanup")

	// ErrInternal: the server failed. The reason is in its log.
	ErrInternal = newCode("internal", "the server failed to handle the request")
	// ErrLeaderForwardInterrupted: the request reached the leader and the
	// connection broke before the answer. The outcome is unknown.
	ErrLeaderForwardInterrupted = newCode("leader_forward_interrupted", "the connection to the leader broke before its answer; the request "+maybeApplied)
	// ErrLeaderUnavailable: no leader can take the write now. It was not
	// applied and never will be, so any request can be repeated.
	ErrLeaderUnavailable = newCode("leader_unavailable", "no leader can take the request now; repeat it shortly")
	// ErrNotLeader: the node leads no shard of its Raft cluster, so it has no
	// tasks to hand out and takes none. Only a stream answers it: over HTTP a
	// node sends the request on to the leader.
	ErrNotLeader = newCode("not_leader", "this node leads no shard of the cluster; open the stream on the leader")
	// ErrAuthUnavailable: the token could not be checked.
	ErrAuthUnavailable = newCode("auth_unavailable", "the token cannot be checked now; retry shortly")
	// ErrPublishIncomplete: a message that was published to a topic is stored for
	// some of its subscriptions and may be missing for the others. Publishing it
	// again under the same ID stores what is missing.
	ErrPublishIncomplete = newCode("publish_incomplete", "the message is stored for some of its subscriptions only; publish it again with its messageId until all of them have it")
	// ErrFeatureUnavailable: the installation does not offer the feature. The
	// message names the setting that turns it on, or the cluster version it
	// needs.
	ErrFeatureUnavailable = newCode("feature_unavailable", "this installation does not offer the feature")
	// ErrNotReady: a readiness probe failed.
	ErrNotReady = newCode("not_ready", "the node cannot serve its role now")
	// ErrMemberNotReady: the node that is being added does not answer yet, or
	// does not have the log yet. The same request goes on from there.
	ErrMemberNotReady = newCode("member_not_ready", "the new member is not ready yet; repeat the request")
	// ErrLeaderForwardTimeout: the request reached the leader, which did not
	// answer in time. The outcome is unknown.
	ErrLeaderForwardTimeout = newCode("leader_forward_timeout", "the leader did not answer in time; the request "+maybeApplied)
	// ErrOutcomeUnknown: the write was handed to replication and its outcome
	// never became known, for example because the leader lost the leadership
	// before a majority confirmed it.
	ErrOutcomeUnknown = newCode("outcome_unknown", "the write "+maybeApplied)
)

// maybeApplied is what a client has to know when a write has no known outcome.
const maybeApplied = "may or may not have been applied; a retry of a create must use the same task ID or idempotency key"

// LeaderHint is satisfied by an error that refuses a write because this node
// does not lead the Raft group. It carries the HTTP base URL of the leader
// ("http://node-2:8080"), or "" when none is known. The HTTP layer forwards
// the request there, which is safe because a node that refuses a write this
// way has written nothing.
//
// The interface lives in pkg/domain so the storage layer (where the
// error is constructed) and the HTTP layer (where it's interpreted)
// share a vocabulary without introducing a circular dependency.
type LeaderHint interface {
	error
	LeaderHTTPAddr() string
}

// Reasons a create is refused with invalid_request.
var (
	// ErrDeduplicationWithIdempotency rejects a create that carries both an
	// idempotency key and a deduplication key. Each key alone decides whether
	// a create writes a new task, so together they would contradict each
	// other (ADR 0004).
	ErrDeduplicationWithIdempotency = ErrInvalidRequest.Withf("'idempotencyKey' and 'deduplicationKey' are mutually exclusive")
	// ErrTaskIDWithIdempotency rejects a create that carries both a task ID
	// and an idempotency key: a named task is already idempotent by its ID.
	ErrTaskIDWithIdempotency = ErrInvalidRequest.Withf("'taskId' and 'idempotencyKey' are mutually exclusive")
	// ErrTaskIDWithDeduplication rejects a create that carries both a task ID
	// and a deduplication key. Each one decides whether the create writes, so
	// together they would contradict each other.
	ErrTaskIDWithDeduplication = ErrInvalidRequest.Withf("'taskId' and 'deduplicationKey' are mutually exclusive")
	// ErrInvalidTaskID rejects a client-chosen task ID outside the allowed
	// shape (see ValidTaskID).
	ErrInvalidTaskID = ErrInvalidRequest.Withf("invalid 'taskId' (%s)", nameRule)
	// ErrInvalidCommand rejects a create under a command outside the allowed
	// shape (see ValidCommand).
	ErrInvalidCommand = ErrInvalidRequest.Withf("invalid 'command' (%s)", nameRule)
)

// nameRule describes the shape of a task ID and of a command.
const nameRule = "1-200 characters from [A-Za-z0-9._:@+-], starting with a letter or digit"

// ValidTaskID reports whether id may name a task: 1 to 200 characters from
// [A-Za-z0-9._:@+-], starting with a letter or digit. '/' is excluded
// because storage keys end in "/<task id>", and NUL because it separates
// binding namespaces.
func ValidTaskID(id string) bool { return validName(id) }

// ValidCommand reports whether a task may be created under cmd. The rule is
// the one of task IDs, and '/' is excluded for the same reason: a command is
// a segment of the storage keys. Tasks stored under another name by a release
// that did not have the rule can still be read and claimed.
func ValidCommand(cmd Command) bool { return validName(string(cmd)) }

func validName(name string) bool {
	if name == "" || len(name) > maxNameLength {
		return false
	}
	for i := range len(name) {
		if !nameByte(name[i], i == 0) {
			return false
		}
	}
	return true
}

// nameByte reports whether c may appear in a task ID or a command;
// punctuation is allowed anywhere but first.
func nameByte(c byte, first bool) bool {
	if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
		return true
	}
	return !first && strings.IndexByte("._:@+-", c) >= 0
}

const maxNameLength = 200
