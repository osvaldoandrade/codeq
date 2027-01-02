//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"context"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// recordOp reads a record and writes it again, which gives the order of its fields and
// the ones that are left out.
func recordOp[T any](name, from string) Op {
	return Op{
		Name: name, In: "json", Out: "json", From: "the fields of " + from + ", written by encoding/json",
		Do: func(in Args) Answer { return ok(encoded(decoded[T](in, 0))) },
	}
}

// storedRecordOp is recordOp for a record that the store has in another form than an
// answer, and reads in another way.
func storedRecordOp[T any](name, from string, record func(a Args, i int) T) Op {
	return Op{
		Name: name, In: "json", Out: "answered stored", From: "the fields of " + from + ", read by sonic, and written by encoding/json and by sonic, here with sorted keys of maps",
		Do: func(in Args) Answer {
			stored, err := storedJSON.Marshal(record(in, 0))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(record(in, 0)), stored)
		},
	}
}

var recordOps = []Op{
	storedRecordOp[*domain.Task]("record.task", "pkg/domain.Task", Args.task),
	storedRecordOp[domain.ResultRecord]("record.result", "pkg/domain.ResultRecord", Args.outcome),
	recordOp[domain.QueueStats]("record.queue_stats", "pkg/domain.QueueStats"),
	recordOp[domain.QueuePause]("record.pause", "pkg/domain.QueuePause"),
	recordOp[queuetopic.Topic]("record.topic", "internal/core/queuetopic.Topic"),
	recordOp[queuetopic.Subscription]("record.subscription", "internal/core/queuetopic.Subscription"),
	recordOp[schedule.Schedule]("record.schedule", "internal/core/schedule.Schedule"),
	recordOp[callback.Delivery]("record.delivery", "internal/core/callback.Delivery"),
	recordOp[audit.Record]("record.audit", "internal/core/audit.Record"),
	recordOp[absoluteIdentity]("record.absolute", adapter+"absoluteIdentity"),
	{
		Name: "trace.parent", In: "trace_parent trace_state", Out: "trace_parent trace_state", From: "internal/observability/tracing.ContextWithRemoteParent, internal/observability/tracing.TraceContextStrings",
		Do: func(in Args) Answer {
			parent, state := tracing.TraceContextStrings(tracing.ContextWithRemoteParent(context.Background(), in.Text(0), in.Text(1)))
			return ok(parent, state)
		},
	},
}
