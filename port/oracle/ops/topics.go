//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
)

var topicOps = []Op{
	{
		Name: "topic.new", In: "tenant name policy now", Out: "topic burst lowest_priority", From: "internal/core/queuetopic.New, Dispatch.Burst, Policy.LowestPriority",
		Do: func(in Args) Answer {
			made, err := queuetopic.New(in.Text(0), in.Text(1), decoded[queuetopic.Policy](in, 2), in.Time(3))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(made), made.Policy.Burst(), made.Policy.LowestPriority())
		},
	},
	{
		Name: "topic.with_defaults", In: "policy defaults", Out: "policy", From: "internal/core/queuetopic.Policy.WithDefaults",
		Do: func(in Args) Answer {
			return ok(encoded(decoded[queuetopic.Policy](in, 0).WithDefaults(decoded[queuetopic.Policy](in, 1))))
		},
	},
	{
		Name: "topic.same_policy", In: "policy policy", Out: "same", From: "internal/core/queuetopic.SamePolicy",
		Do: func(in Args) Answer {
			return ok(queuetopic.SamePolicy(decoded[queuetopic.Policy](in, 0), decoded[queuetopic.Policy](in, 1)))
		},
	},
	{
		Name: "topic.priority", In: "policy priority", Out: "allowed", From: "internal/core/queuetopic.Policy.AllowsPriority, " + adapter + "checkPriority",
		Do: func(in Args) Answer {
			policy := decoded[queuetopic.Policy](in, 0)
			if err := checkPriority(policy, in.Int(1)); err != nil {
				return refused(err)
			}
			return ok(policy.AllowsPriority(in.Int(1)))
		},
	},
	{
		Name: "topic.dead_letter", In: "name target targets_policy", Out: "", From: "internal/core/queuetopic.CheckDeadLetterTopic, where the policy of a topic that is not there is empty",
		Do: func(in Args) Answer {
			target := optional[queuetopic.Policy](in, 2)
			return accepted(queuetopic.CheckDeadLetterTopic(in.Text(0), in.Text(1), func(string) (queuetopic.Policy, bool, error) {
				if target == nil {
					return queuetopic.Policy{}, false, nil
				}
				return *target, true, nil
			}))
		},
	},
	{
		Name: "topic.subscribable", In: "topic", Out: "", From: "internal/core/queuetopic.Topic.CheckSubscribable",
		Do: func(in Args) Answer { return accepted(decoded[queuetopic.Topic](in, 0).CheckSubscribable()) },
	},
	{
		Name: "topic.read", In: "id record", Out: "topic", From: adapter + "decodeTopic",
		Do: func(in Args) Answer {
			stored, err := decodeTopic(in.Text(0), in.Bytes(1))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(stored))
		},
	},
	{
		Name: "subscription.new", In: "tenant topic name policy filter now", Out: "subscription queue", From: "internal/core/queuetopic.NewSubscription, Subscription.Queue",
		Do: func(in Args) Answer {
			made, err := queuetopic.NewSubscription(in.Text(0), in.Text(1), in.Text(2), decoded[queuetopic.Policy](in, 3), optional[queuetopic.Filter](in, 4), in.Time(5))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(made), encoded(made.Queue()))
		},
	},
	{
		Name: "subscription.same", In: "subscription subscription", Out: "same", From: "internal/core/queuetopic.SameSubscription",
		Do: func(in Args) Answer {
			return ok(queuetopic.SameSubscription(decoded[queuetopic.Subscription](in, 0), decoded[queuetopic.Subscription](in, 1)))
		},
	},
	{
		Name: "subscription.accepts", In: "filter metadata", Out: "accepts", From: "internal/core/queuetopic.Subscription.Accepts",
		Do: func(in Args) Answer {
			wants := queuetopic.Subscription{Filter: optional[queuetopic.Filter](in, 0)}
			return ok(wants.Accepts(decoded[map[string]string](in, 1)))
		},
	},
	{
		Name: "subscription.read", In: "id record", Out: "subscription", From: adapter + "decodeSubscription",
		Do: func(in Args) Answer {
			stored, err := decodeSubscription(in.Text(0), in.Bytes(1))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(stored))
		},
	},
	{
		Name: "queue.read_pause", In: "record", Out: "pause is_one", From: adapter + "decodePause",
		Do: func(in Args) Answer {
			pause, known := decodePause(in.Bytes(0))
			return ok(encoded(pause), known)
		},
	},
}
