//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"math"
	"math/rand"

	"github.com/bytedance/sonic"

	"github.com/osvaldoandrade/codeq/internal/backoff"
	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// task returns a field that holds a task as the store has it. Its strings keep bytes that are no
// UTF-8.
func (a Args) task(i int) *domain.Task {
	task := decodedBy[domain.Task](a, i, sonic.Unmarshal)
	return &task
}

// outcome returns a field that holds the record of a result. Its numbers keep their digits.
func (a Args) outcome(i int) domain.ResultRecord {
	return decodedBy[domain.ResultRecord](a, i, recordJSON.Unmarshal)
}

var taskOps = []Op{
	{
		Name: "task.end_attempt", In: "task outcome text at", Out: "attempt task", From: "internal/core/task.EndAttempt, internal/core/task.LogAttempt",
		Do: func(in Args) Answer {
			task := in.task(0)
			attempt := coretask.EndAttempt(task, domain.AttemptOutcome(in.Text(1)), in.Text(2))
			coretask.LogAttempt(task, attempt, in.Time(3))
			return ok(encoded(attempt), encoded(task))
		},
	},
	{
		Name: "task.outcome_of", In: "status", Out: "outcome finished", From: "internal/core/task.OutcomeOf, pkg/domain.TaskStatus.Finished",
		Do: func(in Args) Answer {
			status := domain.TaskStatus(in.Text(0))
			return ok(string(coretask.OutcomeOf(status)), status.Finished())
		},
	},
	{
		Name: "task.cancel", In: "task reason at", Out: "task", From: "internal/core/task.Cancel.Validate, internal/core/task.AlreadyFinished, internal/core/task.RequestCancel",
		Do: func(in Args) Answer {
			task := in.task(0)
			if err := (coretask.Cancel{Reason: in.Text(1)}).Validate(); err != nil {
				return refused(err)
			}
			if err := coretask.AlreadyFinished(task); err != nil {
				return refused(err)
			}
			coretask.RequestCancel(task, in.Text(1), in.Time(2))
			return ok(encoded(task))
		},
	},
	{
		Name: "task.outcome_may", In: "task status", Out: "", From: "internal/core/task.OutcomeMay",
		Do: func(in Args) Answer { return accepted(coretask.OutcomeMay(in.task(0), domain.TaskStatus(in.Text(1)))) },
	},
	{
		Name: "task.submitter_may", In: "task worker", Out: "", From: "internal/core/task.SubmitterMay",
		Do: func(in Args) Answer { return accepted(coretask.SubmitterMay(in.task(0), in.Text(1))) },
	},
	{
		Name: "task.settled_result", In: "task result", Out: "result", From: "internal/core/task.SettledResult",
		Do: func(in Args) Answer {
			return ok(encoded(coretask.SettledResult(in.task(0), in.outcome(1))))
		},
	},
	{
		Name: "task.end_record", In: "task", Out: "result", From: "internal/core/task.EndRecord",
		Do: func(in Args) Answer { return ok(encoded(coretask.EndRecord(in.task(0)))) },
	},
	{
		Name: "task.undo_delivery", In: "task max_attempts max_deferrals", Out: "spent undone task", From: "internal/core/task.AttemptsSpent, internal/core/task.UndoDelivery",
		Do: func(in Args) Answer {
			task, bounds := in.task(0), coretask.Limits{MaxAttempts: in.Int(1), MaxDeferrals: in.Int(2)}
			spent := coretask.AttemptsSpent(task, bounds)
			undone := coretask.UndoDelivery(task, bounds)
			return ok(spent, undone, encoded(task))
		},
	},
	{
		Name: "task.same_delivery", In: "stored claimed", Out: "same", From: "internal/core/task.SameDelivery",
		Do: func(in Args) Answer { return ok(coretask.SameDelivery(in.task(0), in.task(1))) },
	},
	{
		Name: "task.returned", In: "dead_lettered cancelled deferred", Out: "status defer_status", From: "internal/core/task.Returned.Status, Returned.DeferStatus",
		Do: func(in Args) Answer {
			returned := coretask.Returned{DeadLettered: in.Bool(0), Cancelled: in.Bool(1), Deferred: in.Bool(2)}
			return ok(returned.Status(), returned.DeferStatus())
		},
	},
	{
		Name: "task.absolute_replay", In: "task command payload", Out: "changed", From: "internal/core/task.AbsoluteReplayChanged",
		Do: func(in Args) Answer {
			return ok(coretask.AbsoluteReplayChanged(in.task(0), in.command(1), in.Text(2)))
		},
	},
	{
		Name: "task.has_metadata", In: "task metadata", Out: "has", From: adapter + "hasMetadata",
		Do: func(in Args) Answer { return ok(hasMetadata(in.task(0), decoded[map[string]string](in, 1))) },
	},
	{
		Name: "task.dedupe_mapping", In: "task", Out: "value", From: adapter + "mappingOf",
		Do: func(in Args) Answer { return ok(dedupeMappingOf(in.task(0))) },
	},
	{
		Name: "task.done_key", In: "task", Out: "key", From: adapter + "doneKey",
		Do: func(in Args) Answer { return ok(doneKey(in.task(0))) },
	},
}

var deadLetterOps = []Op{
	{
		Name: "dead_letter.origin", In: "task failed_at", Out: "origin", From: adapter + "originOf",
		Do: func(in Args) Answer { return ok(encoded(originOf(in.task(0), in.Time(1)))) },
	},
	{
		Name: "dead_letter.has_been_in", In: "task topic", Out: "has", From: adapter + "hasBeenIn",
		Do: func(in Args) Answer { return ok(hasBeenIn(in.task(0), in.Text(1))) },
	},
	{
		Name: "dead_letter.routed_command", In: "task topic", Out: "command", From: adapter + "routedCommand",
		Do: func(in Args) Answer { return ok(string(routedCommand(in.task(0), in.Text(1)))) },
	},
	{
		Name: "dead_letter.topic_of", In: "command tenant", Out: "topic", From: adapter + "topicOf",
		Do: func(in Args) Answer { return ok(topicOf(in.command(0), in.Text(1))) },
	},
	{
		Name: "absolute.identity", In: "task", Out: "identity", From: adapter + "newAbsoluteIdentity",
		Do: func(in Args) Answer { return ok(encoded(newAbsoluteIdentity(in.task(0)))) },
	},
	{
		Name: "absolute.check", In: "identity task", Out: "", From: adapter + "validateAbsoluteIdentity",
		Do: func(in Args) Answer {
			identity := decoded[absoluteIdentity](in, 0)
			return accepted(absoluteIdentityCheck(&identity, in.task(1)))
		},
	},
	{
		Name: "absolute.policy_deadline", In: "task policy deadline", Out: "deadline task", From: adapter + "applyAbsolutePolicyDeadline",
		Do: func(in Args) Answer {
			task := in.task(0)
			deadline := applyAbsolutePolicyDeadline(task, decoded[queuetopic.Policy](in, 1), in.Time(2))
			return ok(deadline, encoded(task))
		},
	},
}

var messageOps = []Op{
	{
		Name: "message.accepting", In: "metadata subscriptions", Out: "names", From: "internal/core/fanout.Message.Accepting",
		Do: func(in Args) Answer {
			message := fanout.Message{Metadata: decoded[map[string]string](in, 0)}
			return ok(encoded(message.Accepting(decoded[[]queuetopic.Subscription](in, 1))))
		},
	},
	{
		Name: "message.copy", In: "message subscription recipients now", Out: "task delayed is_copy", From: "internal/core/fanout.Message.Copy, Message.Delayed, Message.IsCopy",
		Do: copyOfMessage,
	},
	{
		Name: "message.is_copy", In: "message task subscription", Out: "is", From: "internal/core/fanout.Message.IsCopy",
		Do: func(in Args) Answer { return result(decoded[fanout.Message](in, 0).IsCopy(in.task(1), in.Text(2))) },
	},
	{
		Name: "message.written", In: "recipients stored...", Out: "lists", From: "internal/core/fanout.Recipients.Written",
		Do: func(in Args) Answer {
			stored := map[string]bool{}
			for _, name := range in.Rest(1) {
				stored[name] = true
			}
			return ok(decoded[fanout.Recipients](in, 0).Written(func(name string) bool { return stored[name] }))
		},
	},
}

// copyOfMessage answers with the task that a subscription gets. Its ID is the one of
// the copy, so nothing about it is random.
func copyOfMessage(in Args) Answer {
	message, subscription := decoded[fanout.Message](in, 0), decoded[queuetopic.Subscription](in, 1)
	now := in.Time(3)
	task := message.Copy(subscription, decoded[fanout.Recipients](in, 2), now)
	same, err := message.IsCopy(task, subscription.Name)
	if err != nil {
		return refused(err)
	}
	return ok(encoded(task), message.Delayed(now), same)
}

var backoffOps = []Op{
	{
		Name: "backoff.seconds", In: "policy base max attempts drawn", Out: "seconds",
		From: "internal/backoff.Compute, whose source of random numbers gives drawn modulo the number of choices",
		Do:   backoffSeconds,
	},
}

// constant is a source of random numbers that gives the same one each time.
type constant int64

// Int63 returns the number.
func (c constant) Int63() int64 { return int64(c) }

// Seed changes nothing.
func (constant) Seed(int64) {}

func backoffSeconds(in Args) Answer {
	policy, base, most, attempts := in.Text(0), in.Int(1), in.Int(2), in.Int(3)
	choices := backoff.Compute("exponential", base, most, attempts, nil)
	if policy == "exp_equal_jitter" {
		choices /= 2
	}
	choices++
	source := constant(0)
	if choices > 0 {
		source = constant(in.Int64(4) % int64(choices))
	}
	if choices <= math.MaxInt32 {
		source <<= 32 // Intn takes the upper 31 bits when they are enough.
	}
	// #nosec G404 -- the number is given.
	return ok(backoff.Compute(policy, base, most, attempts, rand.New(source)))
}
