package ops

import (
	"sync/atomic"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The functions of the storage adapter that no exported one shows the result of.
// The types here have the fields of the ones there, in their order: the two are the
// same to the machine.

const adapter = "internal/storage/adapter/pebble."

type entryNote struct {
	key   string
	limit int
	seq   uint64
	held  bool
}

type queueRef struct {
	cmd    domain.Command
	tenant string
}

type owedKey struct {
	callback.LaneDue
	eventID string
}

type auditSpan struct{ lower, upper []byte }

//nolint:unused // the fields make the layout of the type there.
type keyRange struct{ lower, upper []byte }

type absoluteIdentity struct {
	ID          string     `json:"id"`
	TenantID    string     `json:"tenantId"`
	TopicID     string     `json:"topicId"`
	Hash        string     `json:"hash"`
	CreatedAt   time.Time  `json:"createdAt"`
	ExpiresAt   time.Time  `json:"expiresAt"`
	RetiredAt   *time.Time `json:"retiredAt,omitempty"`
	ReplayUntil time.Time  `json:"replayUntil"`
}

// recordJSON reads the record of a result.
//
//go:linkname recordJSON github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.recordJSON
var recordJSON sonic.API

//go:linkname noteEncode github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.entryNote.encode
func noteEncode(n entryNote) []byte

//go:linkname readNote github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.readNote
func readNote(value []byte) entryNote

//go:linkname prefixUpper github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.prefixUpper
func prefixUpper(prefix []byte) []byte

//go:linkname unixSeconds github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.unixSeconds
func unixSeconds(value time.Time) uint64

//go:linkname secondsTime github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.secondsTime
func secondsTime(score uint64) time.Time

//go:linkname unixMillis github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.unixMillis
func unixMillis(t time.Time) uint64

//go:linkname millisAt github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.millisAt
func millisAt(b []byte) time.Time

//go:linkname wholeSecond github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.wholeSecond
func wholeSecond(t time.Time) time.Time

//go:linkname taskLeaseText github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.taskLeaseText
func taskLeaseText(task *domain.Task, until time.Time) string

//go:linkname storedLeaseEnd github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.storedLeaseEnd
func storedLeaseEnd(t *domain.Task) (int64, bool)

//go:linkname absoluteKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.absoluteKey
func absoluteKey(id string) []byte

//go:linkname absoluteRefKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.absoluteRefKey
func absoluteRefKey(id string, key []byte) []byte

//go:linkname absoluteTopicKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.absoluteTopicKey
func absoluteTopicKey(topicID, id string) []byte

//go:linkname absoluteReferenceNamespace github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.absoluteReferenceNamespace
func absoluteReferenceNamespace(key []byte) bool

//go:linkname newAbsoluteIdentity github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.newAbsoluteIdentity
func newAbsoluteIdentity(task *domain.Task) *absoluteIdentity

//go:linkname applyAbsolutePolicyDeadline github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.applyAbsolutePolicyDeadline
func applyAbsolutePolicyDeadline(task *domain.Task, policy queuetopic.Policy, deadline time.Time) time.Time

//go:linkname keyOutboxBody github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.keyOutboxBody
func keyOutboxBody(eventID string) []byte

//go:linkname keyOutboxContent github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.keyOutboxContent
func keyOutboxContent(until time.Time, eventID string) []byte

//go:linkname keyOutboxDue github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.keyOutboxDue
func keyOutboxDue(d *callback.Delivery) []byte

//go:linkname keyOutboxFailed github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.keyOutboxFailed
func keyOutboxFailed(d *callback.Delivery) []byte

//go:linkname prefixOutboxState github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.prefixOutboxState
func prefixOutboxState(tenantID string, state callback.State) []byte

//go:linkname readOwedKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.readOwedKey
func readOwedKey(key []byte) owedKey

//go:linkname occurredAt github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.occurredAt
func occurredAt(key []byte) time.Time

//go:linkname auditKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.auditKey
func auditKey(record audit.Record) []byte

//go:linkname auditSpanOf github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.auditSpanOf
func auditSpanOf(query audit.Query) (auditSpan, error)

//go:linkname scheduleKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.scheduleKey
func scheduleKey(id string) []byte

//go:linkname topicKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.topicKey
func topicKey(topicID string) []byte

//go:linkname subscriptionKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.subscriptionKey
func subscriptionKey(tenantID, topic, name string) []byte

//go:linkname memberKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.memberKey
func memberKey(id string) []byte

//go:linkname refOf github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.refOf
func refOf(cmd domain.Command, tenantID string) queueRef

//go:linkname stateKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.queueRef.stateKey
func stateKey(ref queueRef) []byte

//go:linkname refOfStateKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.refOfStateKey
func refOfStateKey(key []byte) (queueRef, bool)

//go:linkname queueCursor github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.queueRef.cursor
func queueCursor(ref queueRef) string

//go:linkname queueOfCursor github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.queueOfCursor
func queueOfCursor(query domain.QueueQuery) (queueRef, error)

//go:linkname stateRanges github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.stateRanges
func stateRanges(cmd domain.Command, tenantID string, state domain.QueueState) ([]keyRange, error)

//go:linkname resumePoint github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.resumePoint
func resumePoint(ranges []keyRange, cursor string) (int, []byte, error)

//go:linkname shardOf github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.shardOf
func shardOf(key string, shards int) int

//go:linkname taskContentHash github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.taskContentHash
func taskContentHash(cmd domain.Command, payload string) string

//go:linkname topicOf github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.topicOf
func topicOf(cmd domain.Command, tenant string) string

//go:linkname checkPriority github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.checkPriority
func checkPriority(policy queuetopic.Policy, priority int) error

//go:linkname originOf github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.originOf
func originOf(t *domain.Task, failedAt time.Time) *domain.DeadLetter

//go:linkname hasBeenIn github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.hasBeenIn
func hasBeenIn(t *domain.Task, topic string) bool

//go:linkname routedCommand github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.routedCommand
func routedCommand(t *domain.Task, topic string) domain.Command

//go:linkname mayBeDue github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.mayBeDue
func mayBeDue(record []byte, now time.Time) bool

//go:linkname decodePause github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.decodePause
func decodePause(body []byte) (domain.QueuePause, bool)

//go:linkname hasMetadata github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.hasMetadata
func hasMetadata(task *domain.Task, want map[string]string) bool

//go:linkname decodeTopic github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.decodeTopic
func decodeTopic(topicID string, record []byte) (queuetopic.Topic, error)

//go:linkname decodeSubscription github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.decodeSubscription
func decodeSubscription(id string, record []byte) (queuetopic.Subscription, error)

//go:linkname decodeStored github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.decodeStored
func decodeStored(id string, record []byte) (schedule.Schedule, error)

//go:linkname dedupeMappingOf github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.mappingOf
func dedupeMappingOf(t *domain.Task) []byte

//go:linkname doneKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.doneKey
func doneKey(t *domain.Task) []byte

//go:linkname absoluteIdentityCheck github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.validateAbsoluteIdentity
func absoluteIdentityCheck(identity *absoluteIdentity, task *domain.Task) error

// shardedTasks is pebble.ShardedTaskRepository, of which shardOfKey only counts the
// shards.
type shardedTasks struct {
	shards []*pebble.TaskRepository
	next   atomic.Uint64 //nolint:unused // a part of the layout.
}

//go:linkname shardOfKey github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.(*ShardedTaskRepository).shardOfKey
func shardOfKey(s *shardedTasks, cmd domain.Command, tenantID, concurrencyKey string) int

//go:linkname errExpiryNeedsPolicy github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.errExpiryNeedsPolicy
var errExpiryNeedsPolicy *domain.Error

//go:linkname errNoResult github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.errNoResult
var errNoResult *domain.Error

//go:linkname absoluteCount github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.(*DB).absoluteCount
func absoluteCount(db *pebble.DB) (int64, error)

//go:linkname stageAbsoluteReservation github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.(*DB).stageAbsoluteReservation
func stageAbsoluteReservation(db *pebble.DB, b *pebbledb.Batch, count, added int64) error

//go:linkname shardNames github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble.shardNames
func shardNames(shards int) []string
