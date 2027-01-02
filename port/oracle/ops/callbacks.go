//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var callbackOps = []Op{
	{
		Name: "callback.type", In: "status reason", Out: "type", From: "internal/core/callback.TypeOf",
		Do: func(in Args) Answer { return ok(string(callback.TypeOf(domain.TaskStatus(in.Text(0)), in.Text(1)))) },
	},
	{
		Name: "callback.id", In: "task", Out: "id task", From: "internal/core/callback.EventID, internal/core/callback.TaskOf",
		Do: func(in Args) Answer {
			id := callback.EventID(in.task(0))
			task, _ := callback.TaskOf(id)
			return ok(id, task)
		},
	},
	{
		Name: "callback.task_of", In: "id", Out: "task is_one", From: "internal/core/callback.TaskOf",
		Do: func(in Args) Answer {
			task, known := callback.TaskOf(in.Text(0))
			return ok(task, known)
		},
	},
	{
		Name: "callback.event", In: "id task reason result at", Out: "body body_without_content delivery", From: "internal/core/callback.NewEvent, Event.Body, Event.WithoutContent, internal/core/callback.NewDelivery; result is empty for a task that ended without one",
		Do: func(in Args) Answer {
			task, outcome := in.task(1), (*domain.ResultRecord)(nil)
			if len(in.Bytes(3)) > 0 {
				stored := in.outcome(3)
				outcome = &stored
			}
			event := callback.NewEvent(in.Text(0), task, in.Text(2), outcome, in.Time(4))
			return ok(body(event), body(event.WithoutContent()), encoded(callback.NewDelivery(event, task, in.Time(4))))
		},
	},
	{
		Name: "callback.sent_in", In: "delivery trace_parent trace_state", Out: "delivery", From: "internal/core/callback.Delivery.SentIn",
		Do: func(in Args) Answer {
			delivery := decoded[callback.Delivery](in, 0)
			delivery.SentIn(in.Text(1), in.Text(2))
			return ok(encoded(delivery))
		},
	},
	{
		Name: "callback.after", In: "delivery max_attempts window_ns reason final at delay_ns", Out: "delivery another late", From: "internal/core/callback.Policy.After, Policy.Late",
		Do: func(in Args) Answer {
			policy := callback.Policy{MaxAttempts: in.Int(1), Window: time.Duration(in.Int64(2))}
			before := decoded[callback.Delivery](in, 0)
			after, another := policy.After(before, &callback.Failure{Reason: in.Text(3), Final: in.Bool(4)}, in.Time(5), time.Duration(in.Int64(6)))
			return ok(encoded(after), another, policy.Late(before, in.Time(5)))
		},
	},
	{
		Name: "callback.again", In: "delivery now", Out: "delivery", From: "internal/core/callback.Delivery.Again",
		Do: func(in Args) Answer { return ok(encoded(decoded[callback.Delivery](in, 0).Again(in.Time(1)))) },
	},
	{
		Name: "callback.state", In: "text", Out: "state", From: "internal/core/callback.ParseState",
		Do: func(in Args) Answer {
			state, err := callback.ParseState(in.Text(0))
			if err != nil {
				return refused(err)
			}
			return ok(string(state))
		},
	},
}

func body(event callback.Event) []byte {
	text, err := event.Body()
	if err != nil {
		panic(badQuestion(err.Error()))
	}
	return text
}

// policyOf is a webhook policy whose lists are fields with JSON.
func policyOf(in Args) (*webhookpolicy.Policy, error) {
	return webhookpolicy.New(webhookpolicy.Config{AllowedSchemes: decoded[[]string](in, 0), AllowedHosts: decoded[[]string](in, 1), DenyPrivateNetworks: in.Bool(2)})
}

var webhookOps = []Op{
	{
		Name: "webhook.check", In: "url", Out: "", From: "internal/core/task.CheckWebhook",
		Do: func(in Args) Answer { return accepted(coretask.CheckWebhook(in.Text(0))) },
	},
	{
		Name: "webhook.policy", In: "schemes hosts deny_private url", Out: "", From: "internal/webhookpolicy.New, Policy.Check",
		Do: func(in Args) Answer {
			policy, err := policyOf(in)
			if err != nil {
				return refused(err)
			}
			return accepted(policy.Check(in.Text(3)))
		},
	},
	{
		Name: "webhook.dial", In: "schemes hosts deny_private address", Out: "", From: "internal/webhookpolicy.Policy.DialControl",
		Do: func(in Args) Answer {
			policy, err := policyOf(in)
			if err != nil {
				return refused(err)
			}
			return accepted(policy.DialControl("tcp", in.Text(3), nil))
		},
	},
}
