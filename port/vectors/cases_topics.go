//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"fmt"
	"math"
	"time"
)

// somePolicies are the policies of a topic, valid and not.
func somePolicies() []string {
	policies := []string{
		`{}`, `{"priorityTiers":[]}`, `{"priorityTiers":[0]}`, `{"priorityTiers":[5,0,9]}`, `{"priorityTiers":[0,0]}`, `{"priorityTiers":[10]}`, `{"priorityTiers":[-1]}`, `{"priorityTiers":[0,1,2,3,4,5,6,7,8,9]}`, `{"priorityTiers":[0,1,2,3,4,5,6,7,8,9,9]}`,
		`{"priorityTiers":[0],"maxAttempts":5,"retry":{"policy":"exponential","baseSeconds":5,"maxSeconds":900},"deadLetterTopicRef":"dead","retentionSeconds":3600,"dlqRetentionSeconds":7200,"maxConsumers":10}`,
		`{"retry":{}}`, `{"retry":{"policy":"exponential"}}`, `{"retry":{"policy":"none","baseSeconds":1,"maxSeconds":1}}`, `{"retry":{"policy":"fixed","baseSeconds":2,"maxSeconds":1}}`, `{"retry":{"policy":"fixed","baseSeconds":-1,"maxSeconds":1}}`, `{"retry":{"policy":"linear","baseSeconds":1,"maxSeconds":2592000}}`, `{"retry":{"policy":"linear","baseSeconds":1,"maxSeconds":2592001}}`, `{"retry":{"policy":"exp_full_jitter","baseSeconds":1,"maxSeconds":0}}`,
		`{"deadLetterTopicRef":"orders"}`, `{"deadLetterTopicRef":"Dead"}`, `{"deadLetterTopicRef":"dead:mail"}`, `{"deadLetterTopicRef":"cf-dead"}`, `{"deadLetterTopicRef":"a b"}`,
		`{"absoluteExpiry":true}`, `{"absoluteExpiry":true,"retentionSeconds":60}`, `{"absoluteExpiry":true,"retentionSeconds":60,"deadLetterTopicRef":"dead"}`, `{"absoluteExpiry":true,"retentionSeconds":60,"dlqRetentionSeconds":60}`, `{"absoluteExpiry":true,"retentionSeconds":60,"ordered":true,"priorityTiers":[0]}`, `{"absoluteExpiry":true,"retentionSeconds":60,"maxAttempts":1,"visibilityFloor":"2026-10-19T00:00:00-03:00"}`,
		`{"visibilityFloor":"2026-10-19T12:30:59.123456789Z"}`, `{"visibilityFloor":"2026-10-19T12:30:59.12345679Z"}`, `{"visibilityFloor":"0001-01-01T00:00:00Z"}`,
		`{"maxDispatchPerSecond":0.001}`, `{"maxDispatchPerSecond":0.0009}`, `{"maxDispatchPerSecond":100000}`, `{"maxDispatchPerSecond":100000.1}`, `{"maxDispatchPerSecond":-1}`, `{"maxDispatchPerSecond":0.5}`, `{"maxDispatchPerSecond":2.5,"dispatchBurst":7}`, `{"dispatchBurst":7}`, `{"maxDispatchPerSecond":1,"dispatchBurst":100001}`, `{"maxDispatchPerSecond":1,"dispatchBurst":-1}`, `{"maxDispatchPerSecond":1e-3}`,
		`{"maxInFlightPerKey":10000}`, `{"maxInFlightPerKey":10001}`, `{"maxInFlightPerKey":-1}`, `{"ordered":true}`, `{"ordered":true,"priorityTiers":[5]}`, `{"ordered":true,"priorityTiers":[5],"maxInFlightPerKey":1}`, `{"ordered":true,"priorityTiers":[5],"maxInFlightPerKey":2}`, `{"ordered":true,"priorityTiers":[5,6]}`, `{"ordered":true,"priorityTiers":[5],"maxConsumers":2}`,
	}
	for _, field := range []string{"maxAttempts", "maxConsumers", "retentionSeconds", "dlqRetentionSeconds"} {
		for _, n := range []int{-1, 0, 1, 100, 101, 10000, 10001, math.MaxInt32, math.MaxInt32 + 1} {
			policies = append(policies, fmt.Sprintf(`{"priorityTiers":[0],"%s":%d}`, field, n))
		}
	}
	return policies
}

func topicCases() []question {
	var questions []question
	policies := somePolicies()
	const defaults = `{"maxAttempts":5,"retentionSeconds":86400,"dlqRetentionSeconds":1209600}`
	for i, policy := range policies {
		questions = append(questions, ask("topic.new", someTenant, "orders", policy, noon), ask("topic.with_defaults", policy, defaults), ask("topic.same_policy", policy, policy), ask("topic.same_policy", policy, policies[(i+1)%len(policies)]),
			ask("subscription.new", someTenant, "orders", "mail", policy, "", noon))
	}
	questions = append(questions, ask("topic.same_policy", `{"priorityTiers":[1,2]}`, `{"priorityTiers":[2,1]}`), ask("topic.same_policy", `{"visibilityFloor":"2026-10-19T12:00:00Z"}`, `{"visibilityFloor":"2026-10-19T09:00:00-03:00"}`), ask("topic.same_policy", `{"retry":{"policy":"fixed","baseSeconds":1,"maxSeconds":1}}`, `{}`), ask("topic.same_policy", `{"priorityTiers":[]}`, `{"priorityTiers":null}`),
		ask("topic.new", "Acme", "orders", `{}`, noon), ask("topic.new", someTenant, "Orders", `{}`, noon), ask("topic.new", someTenant, "orders:mail", `{}`, noon), ask("topic.new", someTenant, "orders", `{"priorityTiers":[3,1]}`, noon.In(time.FixedZone("", -3*3600))))
	for _, policy := range []string{`{}`, `{"priorityTiers":[0]}`, `{"priorityTiers":[3,7]}`} {
		for priority := -1; priority <= 10; priority++ {
			questions = append(questions, ask("topic.priority", policy, priority))
		}
	}
	return concat(questions, deadLetterTopicCases(), subscriptionCases(), storedTopicCases())
}

func deadLetterTopicCases() []question {
	var questions []question
	for _, ref := range []string{"", "dead", "orders", "Orders"} {
		for _, target := range []string{"", `{}`, `{"deadLetterTopicRef":"orders"}`, `{"deadLetterTopicRef":"dead"}`, `{"deadLetterTopicRef":"orders","absoluteExpiry":true}`} {
			questions = append(questions, ask("topic.dead_letter", "orders", ref, target))
		}
	}
	return append(questions, ask("topic.subscribable", `{}`), ask("topic.subscribable", `{"topicName":"orders","policy":{"absoluteExpiry":true}}`), ask("topic.subscribable", `{"topicName":"orders","policy":{"ordered":true}}`), ask("topic.subscribable", `{"topicName":"Orders"}`))
}

func subscriptionCases() []question {
	filters := []string{"", `{}`, `{"metadata":null}`, `{"metadata":{}}`, `{"metadata":{"kind":"new"}}`, `{"metadata":{"z":"1","a":"<2>"}}`, `{"metadata":{"":"x"}}`, `{"metadata":{"a b":"x"}}`, fmt.Sprintf(`{"metadata":{"k":%q}}`, repeated(2000))}
	metadata := []string{`null`, `{}`, `{"kind":"new"}`, `{"kind":"New"}`, `{"kind":"new","x":"y"}`, `{"z":"1","a":"<2>"}`, `{"z":"1"}`, `{"":"x"}`}
	var questions []question
	for _, filter := range filters {
		questions = append(questions, ask("subscription.new", someTenant, "orders", "mail", `{"priorityTiers":[5,1]}`, filter, noon))
		for _, entries := range metadata {
			questions = append(questions, ask("subscription.accepts", filter, entries))
		}
	}
	for _, names := range [][3]string{{"Acme", "orders", "mail"}, {"acme", "Orders", "mail"}, {"acme", "orders", "Mail"}, {"acme", "orders", ""}, {"acme", "", "mail"}, {"acme", repeated(100), repeated(99)}, {"acme", repeated(100), repeated(100)}, {"acme", "cf-build", "mail"}} {
		questions = append(questions, ask("subscription.new", names[0], names[1], names[2], `{}`, "", noon))
	}
	same := []string{`{}`, `{"filter":{}}`, `{"filter":{"metadata":{"a":"b"}}}`, `{"policy":{"maxAttempts":2}}`, `{"version":7,"name":"x"}`}
	for _, left := range same {
		for _, right := range same {
			questions = append(questions, ask("subscription.same", left, right))
		}
	}
	return questions
}

func storedTopicCases() []question {
	var questions []question
	for _, record := range []string{
		``, `{}`, `null`, `[]`, `{`, `{"topicId":"acme.orders","tenantId":"acme","topicName":"orders","policy":{"priorityTiers":[0],"maxAttempts":0,"deadLetterTopicRef":""},"version":1,"createdAt":"2026-10-19T12:00:00Z","updatedAt":"2026-10-19T12:00:00Z"}`,
		`{"topicId":"acme.orders","tenantId":"acme","topicName":"orders","policy":{"priorityTiers":null,"unknown":1},"version":0}`, `{"topicId":"other.orders","tenantId":"other","topicName":"orders","version":1}`, `{"topicId":"acme.orders","createdAt":"x"}`, `{"topicId":"acme.orders"} x`,
		`{"tenantId":"acme","topicName":"orders","name":"mail","command":"orders:mail","policy":{"priorityTiers":[0]},"filter":{"metadata":{"a":"b"}},"version":1,"createdAt":"2026-10-19T12:00:00Z","updatedAt":"2026-10-19T12:00:00Z"}`,
	} {
		questions = append(questions, ask("topic.read", "acme.orders", record), ask("subscription.read", "acme.orders:mail", record), ask("subscription.read", "acme.orders/mail", record))
	}
	return concat(questions, each("queue.read_pause", ``, `{}`, `null`, `[]`, `{`, `{"paused":true}`, `{"paused":false}`, `{"paused":true,"pausedAt":"2026-10-19T12:00:00Z","pausedBy":"root","pauseReason":"<late>"}`, `{"paused":true,"pausedAt":"x"}`, `{"Paused":true}`, `{"paused":true}x`, `{"paused":"true"}`))
}
