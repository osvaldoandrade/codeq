//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/port/oracle/ops"
)

// noon is the time at which most of the cases happen. It has a fraction, because the
// server keeps nanoseconds.
var noon = time.Date(2026, 10, 19, 12, 30, 59, 123456789, time.UTC)

func at(t time.Time) *time.Time { return &t }

// someTasks are records of tasks: one with nothing, one with every field, and those
// that the rules tell apart.
func someTasks() map[string]domain.Task {
	claimed, offset := noon.Add(2*time.Second), noon.In(time.FixedZone("", -3*3600))
	pending := domain.Task{ID: "t1", Command: someCommand, Payload: `{"n":1}`, Status: domain.StatusPending, LastKnownLocation: domain.LocationPending, TenantID: someTenant, CreatedAt: noon, UpdatedAt: noon}
	running := pending
	running.Status, running.LastKnownLocation, running.WorkerID, running.Attempts = domain.StatusInProgress, domain.LocationInProgress, "w1", 2
	running.ClaimedAt, running.UpdatedAt, running.LeaseUntil = &claimed, claimed, "2026-10-19T12:32:02Z"
	unstamped := running
	unstamped.ClaimedAt = nil
	cancelled := running
	cancelled.CancelRequestedAt, cancelled.CancelReason = at(noon.Add(time.Minute)), "not wanted"
	done := running
	done.Status, done.ResultKey, done.FinishedAt, done.LeaseUntil = domain.StatusCompleted, "codeq/result/t1", at(noon.Add(time.Hour)), ""
	failed := done
	failed.Status, failed.Error = domain.StatusFailed, "boom <b>"
	withdrawn := done
	withdrawn.Status, withdrawn.ResultKey, withdrawn.CancelReason, withdrawn.CancelRequestedAt = domain.StatusCancelled, "", "late", &offset
	absolute := pending
	absolute.ExpiresAt = at(noon.Add(time.Hour))
	full := running
	full.Payload, full.Priority, full.Webhook = "{\"html\":\"\\u003cb\\u003e\",\"z\":[1e21,\u2028]}", 9, "https://hooks.example/a?b=c&d=e"
	full.Metadata = map[string]string{"z": "last", "order": "42", "a<b": "é&"}
	full.TraceParent, full.TraceState, full.MaxAttempts, full.Deferrals, full.MaxDeferrals = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", "k=v", 5, 1, 3
	full.DeduplicationKey, full.ConcurrencyKey, full.ConcurrencyLimit = "order-42", "customer-7", 2
	full.Progress = []byte(`{"percent":50}`)
	full.DeadLetter = &domain.DeadLetter{SourceCommand: "parse", TaskID: "t0", Attempts: 3, Error: "x & y", FailedAt: offset, Path: []domain.Command{"parse", "first"}}
	full.MessageID, full.Subscription, full.Recipients = "m1", "mail", [][]string{{"mail", "search"}, {"late"}}
	full.AttemptLog = []domain.Attempt{{N: 1, WorkerID: "w0", ClaimedAt: &noon, EndedAt: claimed, Outcome: domain.AttemptNacked, Error: "again"}}
	return map[string]domain.Task{"empty": {}, "pending": pending, "running": running, "unstamped": unstamped, "cancelled": cancelled, "done": done, "failed": failed, "withdrawn": withdrawn, "absolute": absolute, "full": full}
}

// kindsOfTasks are the keys of someTasks in a fixed order.
var kindsOfTasks = []string{"empty", "pending", "running", "unstamped", "cancelled", "done", "failed", "withdrawn", "absolute", "full"}

// someStatuses are those of a task, and others.
var someStatuses = []string{"PENDING", "IN_PROGRESS", "COMPLETED", "FAILED", "CANCELLED", "EXPIRED", "", "completed", "x"}

func taskCases() []question {
	tasks := someTasks()
	questions := each("task.outcome_of", someStatuses...)
	for _, kind := range kindsOfTasks {
		task := tasks[kind]
		questions = append(questions, oneTask(task)...)
		for _, other := range []string{kind, "running", "unstamped"} {
			questions = append(questions, ask("task.same_delivery", task, tasks[other]), ask("task.same_delivery", tasks[other], task))
		}
	}
	for i := range 8 {
		questions = append(questions, ask("task.returned", i&1 != 0, i&2 != 0, i&4 != 0))
	}
	return concat(questions, longLogCases(), settledCases(tasks), replayCases(tasks))
}

func oneTask(task domain.Task) []question {
	later := noon.Add(3 * time.Minute)
	questions := []question{
		ask("task.end_record", task), ask("task.dedupe_mapping", task), ask("task.done_key", task), ask("task.has_metadata", task, map[string]string(nil)), ask("task.has_metadata", task, map[string]string{"order": "42"}),
		ask("task.has_metadata", task, map[string]string{"order": "42", "z": "x"}), ask("task.has_metadata", task, map[string]string{"gone": ""}),
		ask("task.cancel", task, "", later), ask("task.cancel", task, "not <needed>", later.In(time.FixedZone("", 7200))), ask("task.cancel", task, repeated(256), later), ask("task.cancel", task, repeated(257), later), ask("task.cancel", task, strings.Repeat("é", 200), later), ask("task.cancel", task, "a\xff", later), ask("task.cancel", task, "a\nb", later),
	}
	if task.AttemptLog != nil {
		return append(questions[:9], ask("task.end_attempt", task, "nack", "why <b>", later), ask("task.end_attempt", task, "completed", "", later), ask("task.undo_delivery", task, 5, 1))
	}
	outcomes := []string{"lease_expired"}
	if task.Status == domain.StatusInProgress {
		outcomes = []string{"completed", "failed", "nack", "deferred", "abandoned", "lease_expired", "cancelled"}
	}
	for _, outcome := range outcomes {
		questions = append(questions, ask("task.end_attempt", task, outcome, "why <b>", later))
	}
	questions = append(questions, ask("task.end_attempt", task, "completed", "", later), ask("task.end_attempt", task, "failed", "a\xffb", later))
	for _, status := range someStatuses {
		questions = append(questions, ask("task.outcome_may", task, status))
	}
	for _, worker := range []string{"", "w1", "W1", "w2"} {
		questions = append(questions, ask("task.submitter_may", task, worker))
	}
	for _, most := range []int{0, 1, 2, 3} {
		questions = append(questions, ask("task.undo_delivery", task, most, 0), ask("task.undo_delivery", task, most, 1), ask("task.undo_delivery", task, 0, most))
	}
	return questions
}

// longLogCases end the attempt of a task whose log is almost, just and more than full.
func longLogCases() []question {
	running := someTasks()["running"]
	var questions []question
	for _, text := range []string{strings.Repeat("é", 1500), repeated(1023) + "é", repeated(1024), repeated(1025)} {
		questions = append(questions, ask("task.end_attempt", running, "failed", text, noon.Add(time.Hour)))
	}
	for _, length := range []int{8, 9, 10, 11, 19, 20, 21} {
		task := someTasks()["running"]
		task.Attempts = length + 1
		for n := range length {
			task.AttemptLog = append(task.AttemptLog, domain.Attempt{N: n + 1, EndedAt: noon.Add(time.Duration(n) * time.Second), Outcome: domain.AttemptLeaseExpired})
		}
		questions = append(questions, ask("task.end_attempt", task, "nack", "again", noon.Add(time.Hour)))
	}
	return questions
}

func settledCases(tasks map[string]domain.Task) []question {
	results := []domain.ResultRecord{
		{},
		{TaskID: "t1", Status: domain.StatusCompleted, CompletedAt: noon, Result: map[string]any{"z": 1, "a": "<b>"}},
		{TaskID: "t1", Status: domain.StatusFailed, CompletedAt: noon, Error: "boom", Artifacts: []domain.ArtifactOut{{Name: "log", URL: "https://x/a?b&c"}}},
	}
	var questions []question
	for _, kind := range kindsOfTasks {
		for _, result := range results {
			questions = append(questions, ask("task.settled_result", tasks[kind], result))
		}
		questions = append(questions, ask("task.settled_result", tasks[kind], aLargeNumber))
	}
	return questions
}

func replayCases(tasks map[string]domain.Task) []question {
	var questions []question
	for _, kind := range []string{"pending", "absolute", "done"} {
		for _, payload := range []string{`{"n":1}`, `{ "n": 1 }`, `{"n":1.0}`, `{"n":2}`, "null", ""} {
			questions = append(questions, ask("task.absolute_replay", tasks[kind], someCommand, payload), ask("task.absolute_replay", tasks[kind], "RENDER", payload), ask("task.absolute_replay", tasks[kind], "parse", payload))
		}
	}
	return questions
}

func deadLetterCases() []question {
	tasks := someTasks()
	second := tasks["failed"]
	second.DeadLetter = &domain.DeadLetter{SourceCommand: "first", TaskID: "t0", Attempts: 1, FailedAt: noon}
	subject := tasks["failed"]
	subject.Command, subject.Error = "orders:mail", "late\n<x>"
	questions := []question{}
	for _, task := range []domain.Task{tasks["empty"], tasks["failed"], tasks["full"], second, subject} {
		questions = append(questions, ask("dead_letter.origin", task, noon), ask("dead_letter.origin", task, noon.In(time.FixedZone("", 3600))))
		for _, topic := range []string{"", someCommand, "RENDER", "parse", "first", "orders", "orders:mail", "dead"} {
			questions = append(questions, ask("dead_letter.has_been_in", task, topic), ask("dead_letter.routed_command", task, topic))
		}
	}
	for _, queue := range queuesOfNames(seeded(21))[:30] {
		questions = append(questions, ask("dead_letter.topic_of", queue[0], queue[1]))
	}
	return concat(questions, absoluteCases(tasks["absolute"]))
}

// absoluteCases are about the identity that stays of a task with a deadline.
func absoluteCases(task domain.Task) []question {
	questions := []question{ask("absolute.identity", task)}
	other, later, moved := task, task, task
	other.Payload, later.ExpiresAt, moved.Command = `{"n":2}`, at(noon.Add(2*time.Hour)), "parse"
	spaced, strange := task, task
	spaced.Payload, strange.TenantID = `{ "n" : 1 }`, "other"
	identity := map[string]any{"id": "t1", "tenantId": "acme", "topicId": "acme.render", "hash": "", "createdAt": noon, "expiresAt": noon.Add(time.Hour), "replayUntil": noon.Add(25 * time.Hour)}
	for _, t := range []domain.Task{task, other, later, moved, spaced, strange} {
		questions = append(questions, ask("absolute.identity", t))
		for _, hash := range []string{"", "0000000000000000000000000000000000000000000000000000000000000000", hashOfPayload(task)} {
			identity["hash"] = hash
			questions = append(questions, ask("absolute.check", identity, t))
		}
	}
	identity["hash"], identity["retiredAt"] = hashOfPayload(task), noon.Add(time.Hour)
	questions = append(questions, ask("absolute.check", identity, task))
	for _, retention := range []int{0, 60, 86400} {
		policy := queuetopic.Policy{RetentionSeconds: retention, AbsoluteExpiry: true}
		questions = append(questions, ask("absolute.policy_deadline", task, policy, noon.Add(2*time.Hour)), ask("absolute.policy_deadline", task, policy, noon.Add(time.Minute)))
		policy.AbsoluteExpiry = false
		questions = append(questions, ask("absolute.policy_deadline", task, policy, noon.Add(2*time.Hour)))
	}
	return questions
}

// hashOfPayload asks the server for the hash in the identity of a task.
func hashOfPayload(task domain.Task) string {
	q := ask("absolute.identity", task)
	answer := must(ops.Ask(q.op, q.in))
	var identity struct{ Hash string }
	if err := json.Unmarshal(answer.Fields[0], &identity); err != nil {
		panic(err)
	}
	return identity.Hash
}

func messageCases() []question {
	tiers := queuetopic.Policy{PriorityTiers: []int{2, 7}, MaxAttempts: 4}
	ordered := queuetopic.Policy{PriorityTiers: []int{3}, Dispatch: queuetopic.Dispatch{Ordered: true}}
	wants := func(name string, policy queuetopic.Policy, metadata map[string]string) queuetopic.Subscription {
		sub := queuetopic.Subscription{TenantID: someTenant, TopicName: "orders", Name: name, Command: queuetopic.SubscriptionCommand("orders", name), Policy: policy}
		if metadata != nil {
			sub.Filter = &queuetopic.Filter{Metadata: metadata}
		}
		return sub
	}
	subscriptions := []queuetopic.Subscription{wants("mail", tiers, nil), wants("search", ordered, map[string]string{"kind": "new"}), wants("audit", queuetopic.Policy{}, map[string]string{}), wants("both", tiers, map[string]string{"kind": "new", "country": "br"})}
	plain := fanout.Message{ID: "m1", TenantID: someTenant, Topic: "orders", Payload: `{"n":1}`}
	rich := plain
	rich.Priority, rich.Webhook, rich.Metadata, rich.MaxAttempts, rich.MaxDeferrals = 12, "https://hooks.example", map[string]string{"kind": "new", "country": "br"}, 2, 1
	rich.TraceParent, rich.TraceState, rich.ConcurrencyKey, rich.ConcurrencyLimit, rich.VisibleAt = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", "k=v", "c", 1, noon.Add(time.Minute)
	var questions []question
	for _, metadata := range []map[string]string{nil, {"kind": "new"}, {"kind": "old", "country": "br"}, {"kind": "new", "country": "br"}, {"Kind": "new"}} {
		questions = append(questions, ask("message.accepting", metadata, subscriptions), ask("message.accepting", metadata, []queuetopic.Subscription{}))
	}
	for _, message := range []fanout.Message{plain, rich} {
		for _, sub := range subscriptions {
			questions = append(questions, ask("message.copy", message, sub, fanout.Recipients{{"mail", "search"}}, noon), ask("message.copy", message, sub, fanout.Recipients(nil), noon.Add(time.Hour)))
		}
	}
	return concat(questions, copyCases(plain), []question{
		ask("message.written", fanout.Recipients{{"a", "b"}, {"c"}}), ask("message.written", fanout.Recipients{{"a", "b"}, {"c"}}, "b"), ask("message.written", fanout.Recipients{{"a", "b"}, {"c"}}, "c"), ask("message.written", fanout.Recipients{{"a"}, {}, {"c"}}, "a"), ask("message.written", fanout.Recipients(nil), "a"),
	})
}

// copyCases ask whether a stored task is a copy of a message.
func copyCases(message fanout.Message) []question {
	copied := domain.Task{ID: "m1:mail", Command: "orders:mail", Payload: message.Payload, TenantID: someTenant, MessageID: "m1", Subscription: "mail"}
	var questions []question
	for _, payload := range []string{`{"n":1}`, `{ "n" : 1 }`, `{"n":1.0}`, `{"n":2}`, `{"n":1} `, `{"n":1}x`, `{"n":1,"n":1}`, ""} {
		task := copied
		task.Payload = payload
		questions = append(questions, ask("message.is_copy", message, task, "mail"), ask("message.is_copy", message, task, "search"))
	}
	marked, foreign, moved := copied, copied, copied
	marked.Metadata, foreign.TenantID, moved.Command = map[string]string{"a": "b"}, "other", "Orders:mail"
	for _, task := range []domain.Task{marked, foreign, moved} {
		questions = append(questions, ask("message.is_copy", message, task, "mail"))
	}
	return questions
}

func backoffCases() []question {
	d := seeded(22)
	policies := []string{"fixed", "linear", "exponential", "exp_full_jitter", "exp_equal_jitter", "", "other", "EXPONENTIAL"}
	var questions []question
	for _, policy := range policies {
		for _, attempts := range []int{-1, 0, 1, 2, 3, 5, 10, 29, 30, 31, 32, 62, 63, 64, 65, 1000, math.MaxInt} {
			questions = append(questions, ask("backoff.seconds", policy, 5, 900, attempts, 3), ask("backoff.seconds", policy, 1, math.MaxInt32, attempts, 1))
		}
		for _, bounds := range [][2]int{{0, 0}, {0, 10}, {10, 0}, {-1, 10}, {10, -1}, {10, 5}, {1, 1}, {math.MaxInt32, math.MaxInt32}, {math.MaxInt, math.MaxInt}, {3, math.MaxInt}, {math.MaxInt / 2, math.MaxInt - 1}} {
			questions = append(questions, ask("backoff.seconds", policy, bounds[0], bounds[1], 1, 7), ask("backoff.seconds", policy, bounds[0], bounds[1], 4, 7))
		}
		for range 40 {
			questions = append(questions, ask("backoff.seconds", policy, 1+d.IntN(120), 1+d.IntN(7200), d.IntN(20), d.IntN(math.MaxInt32)))
		}
	}
	return questions
}
