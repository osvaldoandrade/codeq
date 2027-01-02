//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// command returns a field that names the command of a queue.
func (a Args) command(i int) domain.Command { return domain.Command(a.Text(i)) }

// span is the answer of a function that returns the bounds of a range.
func span(lower, upper []byte) Answer { return ok(lower, upper) }

// keyOfID is an operation that makes the key of a record out of one name.
func keyOfID(name, from string, key func(id string) []byte) Op {
	return Op{Name: name, In: "id", Out: "key", From: adapter + from, Do: func(in Args) Answer { return ok(key(in.Text(0))) }}
}

var recordKeyOps = []Op{
	keyOfID("key.task", "KeyTask", pebble.KeyTask),
	keyOfID("key.result", "KeyResult", pebble.KeyResult),
	keyOfID("key.idempotency", "KeyIdempo", pebble.KeyIdempo),
	keyOfID("key.lease", "KeyLease", pebble.KeyLease),
	keyOfID("key.schedule", "scheduleKey", scheduleKey),
	keyOfID("key.topic", "topicKey", topicKey),
	keyOfID("key.member", "memberKey", memberKey),
	keyOfID("key.absolute", "absoluteKey", absoluteKey),
	keyOfID("key.outbox_body", "keyOutboxBody", keyOutboxBody),
	{
		Name: "key.cluster", In: "", Out: "key", From: adapter + "ClusterKey",
		Do: func(Args) Answer { return ok(pebble.ClusterKey()) },
	},
	{
		Name: "key.describes_cluster", In: "key", Out: "does", From: adapter + "DescribesCluster",
		Do: func(in Args) Answer { return ok(pebble.DescribesCluster(in.Bytes(0))) },
	},
	{
		Name: "key.dedupe", In: "command tenant concurrency_key key", Out: "key", From: adapter + "KeyDedupeWithin, " + adapter + "KeyDedupe",
		Do: func(in Args) Answer {
			return ok(pebble.KeyDedupeWithin(in.command(0), in.Text(1), in.Text(2), in.Text(3)))
		},
	},
	{
		Name: "key.ttl", In: "expire id", Out: "key", From: adapter + "KeyTTLIndex",
		Do: func(in Args) Answer { return ok(pebble.KeyTTLIndex(in.Uint64(0), in.Text(1))) },
	},
	{
		Name: "key.subscription", In: "tenant topic name", Out: "key", From: adapter + "subscriptionKey",
		Do: func(in Args) Answer { return ok(subscriptionKey(in.Text(0), in.Text(1), in.Text(2))) },
	},
	{
		Name: "key.absolute_ref", In: "id key", Out: "key", From: adapter + "absoluteRefKey",
		Do: func(in Args) Answer { return ok(absoluteRefKey(in.Text(0), in.Bytes(1))) },
	},
	{
		Name: "key.absolute_topic", In: "topic_id id", Out: "key", From: adapter + "absoluteTopicKey",
		Do: func(in Args) Answer { return ok(absoluteTopicKey(in.Text(0), in.Text(1))) },
	},
	{
		Name: "key.absolute_refers", In: "key", Out: "does", From: adapter + "absoluteReferenceNamespace",
		Do: func(in Args) Answer { return ok(absoluteReferenceNamespace(in.Bytes(0))) },
	},
	{
		Name: "key.audit", In: "tenant at id", Out: "key", From: adapter + "auditKey",
		Do: func(in Args) Answer {
			return ok(auditKey(audit.Record{TenantID: in.Text(0), At: in.Time(1), ID: in.Text(2)}))
		},
	},
	{
		Name: "key.prefix_end", In: "prefix", Out: "end", From: adapter + "prefixUpper",
		Do: func(in Args) Answer { return ok(prefixUpper(in.Bytes(0))) },
	},
}

var outboxKeyOps = []Op{
	{
		Name: "key.outbox_content", In: "until event_id", Out: "key", From: adapter + "keyOutboxContent",
		Do: func(in Args) Answer { return ok(keyOutboxContent(in.Time(0), in.Text(1))) },
	},
	{
		Name: "key.outbox_due", In: "tenant webhook due occurred event_id", Out: "key", From: adapter + "keyOutboxDue, internal/core/callback.Destination",
		Do: func(in Args) Answer {
			return ok(keyOutboxDue(&callback.Delivery{TenantID: in.Text(0), Webhook: in.Text(1), DueAt: in.Time(2), OccurredAt: in.Time(3), ID: in.Text(4)}))
		},
	},
	{
		Name: "key.outbox_failed", In: "tenant task_id event_id", Out: "key", From: adapter + "keyOutboxFailed",
		Do: func(in Args) Answer {
			return ok(keyOutboxFailed(&callback.Delivery{TenantID: in.Text(0), TaskID: in.Text(1), ID: in.Text(2)}))
		},
	},
	{
		Name: "key.outbox_state", In: "tenant state", Out: "prefix", From: adapter + "prefixOutboxState",
		Do: func(in Args) Answer { return ok(prefixOutboxState(in.Text(0), callback.State(in.Text(1)))) },
	},
	{
		Name: "key.read_outbox_due", In: "key", Out: "tenant destination due occurred event_id", From: adapter + "readOwedKey, " + adapter + "occurredAt",
		Do: func(in Args) Answer {
			key := readOwedKey(in.Bytes(0))
			return ok(key.TenantID, key.Destination, key.DueAt, occurredAt(in.Bytes(0)), key.eventID)
		},
	},
}

var queueKeyOps = []Op{
	{
		Name: "key.pending", In: "command tenant priority sequence id", Out: "key", From: adapter + "KeyPending",
		Do: func(in Args) Answer {
			return ok(pebble.KeyPending(in.command(0), in.Text(1), in.Int(2), in.Uint64(3), in.Text(4)))
		},
	},
	{
		Name: "key.in_progress", In: "command tenant id", Out: "key", From: adapter + "KeyInprog",
		Do: func(in Args) Answer { return ok(pebble.KeyInprog(in.command(0), in.Text(1), in.Text(2))) },
	},
	{
		Name: "key.delayed", In: "command tenant score id", Out: "key", From: adapter + "KeyDelayed",
		Do: func(in Args) Answer {
			return ok(pebble.KeyDelayed(in.command(0), in.Text(1), in.Uint64(2), in.Text(3)))
		},
	},
	{
		Name: "key.dlq", In: "command tenant id", Out: "key", From: adapter + "KeyDLQ",
		Do: func(in Args) Answer { return ok(pebble.KeyDLQ(in.command(0), in.Text(1), in.Text(2))) },
	},
	{
		Name: "key.done", In: "command tenant finished id", Out: "key", From: adapter + "KeyDone, " + adapter + "doneKey",
		Do: func(in Args) Answer {
			return ok(pebble.KeyDone(in.command(0), in.Text(1), in.Uint64(2), in.Text(3)))
		},
	},
	{
		Name: "key.read_queue", In: "key", Out: "command tenant state priority order id behind", From: "internal/storage/queuekey.Read, Entry.Behind",
		Do: func(in Args) Answer {
			entry, known := queuekey.Read(in.Bytes(0))
			if !known {
				return ok()
			}
			return ok(entry.Command, entry.Tenant, string(entry.State), entry.Priority, entry.Order, entry.ID, entry.Behind())
		},
	},
	{
		Name: "range.pending", In: "command tenant", Out: "lower upper", From: adapter + "PrefixPendingAllPrios",
		Do: func(in Args) Answer { return span(pebble.PrefixPendingAllPrios(in.command(0), in.Text(1))) },
	},
	{
		Name: "range.pending_priority", In: "command tenant priority", Out: "lower upper", From: adapter + "PrefixPendingPrio",
		Do: func(in Args) Answer { return span(pebble.PrefixPendingPrio(in.command(0), in.Text(1), in.Int(2))) },
	},
	{
		Name: "range.in_progress", In: "command tenant", Out: "lower upper", From: adapter + "PrefixInprog",
		Do: func(in Args) Answer { return span(pebble.PrefixInprog(in.command(0), in.Text(1))) },
	},
	{
		Name: "range.delayed", In: "command tenant", Out: "lower upper", From: adapter + "PrefixDelayed",
		Do: func(in Args) Answer { return span(pebble.PrefixDelayed(in.command(0), in.Text(1))) },
	},
	{
		Name: "range.delayed_until", In: "command tenant score", Out: "lower upper", From: adapter + "PrefixDelayedUpTo",
		Do: func(in Args) Answer {
			return span(pebble.PrefixDelayedUpTo(in.command(0), in.Text(1), in.Uint64(2)))
		},
	},
	{
		Name: "range.dlq", In: "command tenant", Out: "lower upper", From: adapter + "PrefixDLQ",
		Do: func(in Args) Answer { return span(pebble.PrefixDLQ(in.command(0), in.Text(1))) },
	},
	{
		Name: "range.done", In: "command tenant", Out: "lower upper", From: adapter + "PrefixDone",
		Do: func(in Args) Answer { return span(pebble.PrefixDone(in.command(0), in.Text(1))) },
	},
	{
		Name: "range.ttl", In: "", Out: "lower upper", From: adapter + "PrefixTTL",
		Do: func(Args) Answer { return span(pebble.PrefixTTL()) },
	},
	{
		Name: "range.lease", In: "", Out: "lower upper", From: adapter + "PrefixLease",
		Do: func(Args) Answer { return span(pebble.PrefixLease()) },
	},
}

var stateKeyOps = []Op{
	{
		Name: "key.queue_state", In: "command tenant", Out: "key", From: adapter + "refOf, queueRef.stateKey",
		Do: func(in Args) Answer { return ok(stateKey(refOf(in.command(0), in.Text(1)))) },
	},
	{
		Name: "key.read_queue_state", In: "key", Out: "command tenant", From: adapter + "refOfStateKey",
		Do: func(in Args) Answer {
			ref, known := refOfStateKey(in.Bytes(0))
			if !known {
				return ok()
			}
			return ok(string(ref.cmd), ref.tenant)
		},
	},
	{
		Name: "note.write", In: "key limit sequence held", Out: "note", From: adapter + "entryNote.encode",
		Do: func(in Args) Answer {
			return ok(noteEncode(entryNote{key: in.Text(0), limit: in.Int(1), seq: in.Uint64(2), held: in.Bool(3)}))
		},
	},
	{
		Name: "note.read", In: "note", Out: "key limit sequence held", From: adapter + "readNote",
		Do: func(in Args) Answer {
			note := readNote(in.Bytes(0))
			return ok(note.key, note.limit, note.seq, note.held)
		},
	},
}
