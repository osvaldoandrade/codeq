//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"fmt"
	"strconv"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// nameOp is an operation that says whether a name is a valid one.
func nameOp(name, from string, valid func(string) bool) Op {
	return Op{Name: name, In: "text", Out: "valid", From: from, Do: func(in Args) Answer { return ok(valid(in.Text(0))) }}
}

var nameOps = []Op{
	nameOp("name.task_id", "pkg/domain.ValidTaskID", domain.ValidTaskID),
	nameOp("name.command", "pkg/domain.ValidCommand", func(s string) bool { return domain.ValidCommand(domain.Command(s)) }),
	nameOp("name.worker", "pkg/domain.ValidWorkerID", domain.ValidWorkerID),
	nameOp("name.message", "internal/core/fanout.ValidID", fanout.ValidID),
	nameOp("name.takes_messages", "internal/core/queuetopic.TakesMessages", queuetopic.TakesMessages),
	{
		Name: "name.schedule", In: "tenant name", Out: "", From: "internal/core/schedule.ValidateIdentity",
		Do: func(in Args) Answer { return accepted(schedule.ValidateIdentity(in.Text(0), in.Text(1))) },
	},
	{
		Name: "name.topic", In: "tenant name", Out: "", From: "internal/core/queuetopic.ValidateIdentity",
		Do: func(in Args) Answer { return accepted(queuetopic.ValidateIdentity(in.Text(0), in.Text(1))) },
	},
	{
		Name: "name.message_topic", In: "tenant name", Out: "", From: "internal/core/queuetopic.ValidateMessageTopic",
		Do: func(in Args) Answer { return accepted(queuetopic.ValidateMessageTopic(in.Text(0), in.Text(1))) },
	},
	{
		Name: "name.subscription", In: "tenant topic name", Out: "", From: "internal/core/queuetopic.ValidateSubscriptionIdentity",
		Do: func(in Args) Answer {
			return accepted(queuetopic.ValidateSubscriptionIdentity(in.Text(0), in.Text(1), in.Text(2)))
		},
	},
	{
		Name: "name.subscription_queue", In: "topic name", Out: "command", From: "internal/core/queuetopic.SubscriptionCommand",
		Do: func(in Args) Answer { return ok(string(queuetopic.SubscriptionCommand(in.Text(0), in.Text(1)))) },
	},
	{
		Name: "name.split_subscription", In: "queue", Out: "topic name is_one", From: "internal/core/queuetopic.SplitSubscription",
		Do: func(in Args) Answer { return ok(values(queuetopic.SplitSubscription(in.Text(0)))...) },
	},
	{
		Name: "name.copy", In: "message subscription", Out: "id", From: "internal/core/fanout.CopyID",
		Do: func(in Args) Answer { return ok(fanout.CopyID(in.Text(0), in.Text(1))) },
	},
	{
		Name: "text.quote", In: "text", Out: "quoted shortened", From: "fmt.Sprintf with %q and %.64q, with which messages show a text",
		Do: func(in Args) Answer { return ok(strconv.Quote(in.Text(0)), fmt.Sprintf("%.64q", in.Text(0))) },
	},
}

// values are the results of a function that returns three.
func values[A, B, C any](a A, b B, c C) []any { return []any{a, b, c} }

var ruleOps = []Op{
	{
		Name: "rule.concurrency", In: "key limit", Out: "", From: "pkg/domain.ValidateConcurrency",
		Do: func(in Args) Answer { return accepted(domain.ValidateConcurrency(in.Text(0), in.Int(1))) },
	},
	{
		Name: "rule.metadata", In: "metadata", Out: "", From: "pkg/domain.ValidateMetadata",
		Do: func(in Args) Answer { return accepted(domain.ValidateMetadata(decoded[map[string]string](in, 0))) },
	},
	{
		Name: "rule.metadata_filter", In: "metadata", Out: "", From: "pkg/domain.ValidateMetadataFilter",
		Do: func(in Args) Answer {
			return accepted(domain.ValidateMetadataFilter(decoded[map[string]string](in, 0)))
		},
	},
	{
		Name: "rule.queue_state", In: "text", Out: "state finished_status purgeable", From: "pkg/domain.ParseQueueState, QueueState.FinishedStatus, QueueState.Purgeable",
		Do: func(in Args) Answer {
			state, err := domain.ParseQueueState(in.Text(0))
			if err != nil {
				return refused(err)
			}
			status, _ := state.FinishedStatus()
			return ok(string(state), string(status), state.Purgeable())
		},
	},
	{
		Name: "rule.priority", In: "priority", Out: "priority", From: "internal/core/task.NormalizePriority",
		Do: func(in Args) Answer { return ok(coretask.NormalizePriority(in.Int(0))) },
	},
	{
		Name: "rule.page_size", In: "limit", Out: "size", From: "internal/core/paging.Size",
		Do: func(in Args) Answer { return result(paging.Size(in.Int(0))) },
	},
	{
		Name: "rule.task_page_size", In: "limit", Out: "size", From: "internal/services.pageSize",
		Do: func(in Args) Answer { return result(taskPageSize(in.Int(0))) },
	},
	{
		Name: "rule.create", In: "command webhook idempotency_key deduplication_key task_id", Out: "", From: "internal/services.validateCreate",
		Do: func(in Args) Answer {
			return accepted(validateCreate(in.command(0), in.Text(1), in.Text(2), in.Text(3), in.Text(4)))
		},
	},
	{
		Name: "rule.requested", In: "max_deferrals metadata", Out: "", From: "internal/core/task.CheckRequested",
		Do: func(in Args) Answer {
			return accepted(coretask.CheckRequested(in.Int(0), decoded[map[string]string](in, 1)))
		},
	},
	{
		Name: "rule.outcome", In: "submitted", Out: "artifacts", From: "internal/services.validateOutcome, internal/services.keptArtifacts",
		Do: func(in Args) Answer {
			submitted := decoded[domain.SubmitResultRequest](in, 0)
			if err := validateOutcome(submitted); err != nil {
				return refused(err)
			}
			return ok(encoded(keptArtifacts(submitted.Artifacts)))
		},
	},
	{
		Name: "limit.check", In: "limit setting value", Out: "", From: "internal/core/limits.Limits and its methods",
		Do: checkLimit,
	},
	{
		Name: "limit.delay", In: "max delay run_at now", Out: "visible_at", From: "internal/core/limits.Limits.Delay, Limits.VisibleAt",
		Do: func(in Args) Answer {
			declared, now := limits.Limits{MaxDelaySeconds: in.Int(0)}, in.Time(3)
			if err := declared.Delay(in.Int(1), in.Time(2), now); err != nil {
				return refused(err)
			}
			return result(declared.VisibleAt(in.Int(1), in.Time(2), func() time.Time { return now }))
		},
	},
}

// checkLimit applies one of the limits that compare a number with a setting.
func checkLimit(in Args) Answer {
	setting, value := in.Int(1), in.Int(2)
	most := int64(setting)
	checks := map[string]func() error{
		"body":         func() error { return limits.Limits{MaxBodyBytes: most}.Body(int64(value)) },
		"claim_lease":  func() error { return limits.Limits{MaxLeaseSeconds: setting}.ClaimLease(value) },
		"extend_lease": func() error { return limits.Limits{MaxLeaseSeconds: setting}.ExtendLease(value) },
		"create_batch": func() error { return limits.Limits{MaxCreateBatch: setting}.CreateBatch(value) },
		"result_batch": func() error { return limits.Limits{MaxResultBatch: setting}.ResultBatch(value) },
		"claim_batch":  func() error { return limits.Limits{MaxClaimBatch: setting}.ClaimBatch(value) },
		"interval": func() error {
			return limits.Limits{MinScheduleIntervalSeconds: setting}.ScheduleInterval(in.Seconds(2))
		},
		"ready":         func() error { return limits.Limits{MaxReadyPerStream: most}.Ready(int64(value)) },
		"tasks":         func() error { return limits.Limits{MaxQueuedPerQueue: most}.Task(int64(value)) },
		"schedules":     func() error { return limits.Limits{MaxSchedulesPerTenant: most}.Schedule(int64(value)) },
		"topics":        func() error { return limits.Limits{MaxTopicsPerTenant: most}.Topic(int64(value)) },
		"subscriptions": func() error { return limits.Limits{MaxSubscriptionsPerTopic: most}.Subscription(int64(value)) },
	}
	check, known := checks[in.Text(0)]
	if !known {
		panic(badQuestion("no limit " + in.Text(0)))
	}
	return accepted(check())
}
