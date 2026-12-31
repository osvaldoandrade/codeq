package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0020 through the production router: what a topic says happens to the
// tasks of the queue with its name.

// newPolicyServer starts a node whose own backoff is an hour, so whatever comes
// back sooner follows the topic of its queue.
func newPolicyServer(t *testing.T, numShards int) finishedClient {
	t.Helper()
	path := t.TempDir() + "/pebble"
	cfg := newTopicPebbleConfig(t, path)
	cfg.BackoffBaseSeconds, cfg.BackoffMaxSeconds = 3600, 3600
	cfg.PersistenceConfig, _ = json.Marshal(map[string]any{topicPersistencePathKey: path, "numShards": numShards})
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	SetupMappings(app)
	server := httptest.NewServer(openapi.Check(t, app.Engine))
	t.Cleanup(func() { server.Close(); _ = app.TracingShutdown(context.Background()) })
	return newFinishedClient(t, server.URL)
}

// topic stores a topic, or tries to.
func (c finishedClient) topic(want int, name, policy string) string {
	c.t.Helper()
	return c.call(want, http.MethodPut, "/admin/topics/"+name, policy, nil)
}

// post creates a task from the fields of its request.
func (c finishedClient) post(want int, fields string) (string, domain.Task) {
	c.t.Helper()
	var task domain.Task
	if want != http.StatusAccepted {
		return c.call(want, http.MethodPost, "/tasks", `{"payload":{},`+fields+`}`, nil), task
	}
	return c.call(want, http.MethodPost, "/tasks", `{"payload":{},`+fields+`}`, &task), task
}

// nack gives a task back and returns where it is now and for how long.
func (c finishedClient) nack(id, body string) (status string, delaySeconds int) {
	c.t.Helper()
	var answer struct {
		Status       string
		DelaySeconds int
	}
	c.call(http.StatusOK, http.MethodPost, "/tasks/"+id+"/nack", body, &answer)
	return answer.Status, answer.DelaySeconds
}

// deliveries claims a task and gives it back until it is dead-lettered.
func (c finishedClient) deliveries(id, command string) int {
	c.t.Helper()
	for n := 1; ; n++ {
		c.claim(id, command, 60)
		if status, _ := c.nack(id, `{"reason":"boom"}`); status == "dlq" {
			return n
		}
	}
}

func TestTopicPolicyIsEnforcedE2E(t *testing.T) {
	t.Parallel()
	for _, shards := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			c := newPolicyServer(t, shards)
			t.Run("attempts", c.with(attemptsFollowTheTopic))
			t.Run("priorities", c.with(prioritiesFollowTheTopic))
			t.Run("retry", c.with(retryFollowsTheTopic))
			t.Run("retention", c.with(retentionFollowsTheTopic))
			t.Run("dead letters", c.with(deadLettersFollowTheTopic))
			t.Run("a queue of any name", c.with(aQueueOfAnyNameFollowsItsTopic))
		})
	}
}

func (c finishedClient) with(test func(finishedClient)) func(*testing.T) {
	return func(t *testing.T) { c.t = t; test(c) }
}

func attemptsFollowTheTopic(c finishedClient) {
	c.topic(http.StatusCreated, "patient", `{"priorityTiers":[0],"maxAttempts":10}`)
	if _, task := c.post(http.StatusAccepted, `"command":"patient","taskId":"by-topic"`); task.MaxAttempts != 10 {
		c.t.Errorf("the task says %d attempts", task.MaxAttempts)
	}
	if n := c.deliveries("by-topic", "patient"); n != 10 {
		c.t.Errorf("delivered %d times, want the 10 of the topic", n)
	}
	c.post(http.StatusAccepted, `"command":"patient","taskId":"by-itself","maxAttempts":2`)
	if n := c.deliveries("by-itself", "patient"); n != 2 {
		c.t.Errorf("delivered %d times, want the 2 of the task", n)
	}
	c.post(http.StatusAccepted, `"command":"no-topic","taskId":"by-server"`)
	if n := c.deliveries("by-server", "no-topic"); n != 5 {
		c.t.Errorf("delivered %d times, want the 5 of the server", n)
	}
}

func prioritiesFollowTheTopic(c finishedClient) {
	if raw := c.topic(http.StatusUnprocessableEntity, "tiered", `{"priorityTiers":[1,10],"maxAttempts":5}`); !strings.Contains(raw, "priorityTiers") {
		c.t.Errorf("priority 10 as a tier: %s", raw)
	}
	c.topic(http.StatusCreated, "tiered", `{"priorityTiers":[1,3],"maxAttempts":5}`)
	for fields, want := range map[string]int{
		`"command":"tiered","priority":3`: http.StatusAccepted,
		`"command":"tiered","priority":2`: http.StatusBadRequest,
		`"command":"tiered"`:              http.StatusBadRequest,
		`"command":"no-topic"`:            http.StatusAccepted,
	} {
		raw, _ := c.post(want, fields)
		if want == http.StatusBadRequest && (!strings.Contains(raw, `"error":"invalid_request"`) || !strings.Contains(raw, "allows 1, 3, not")) {
			c.t.Errorf("%s: %s", fields, raw)
		}
	}
	batch := c.call(http.StatusOK, http.MethodPost, "/tasks/batch", `{"tasks":[{"command":"tiered","payload":{},"priority":1},{"command":"tiered","payload":{},"priority":4}]}`, nil)
	if strings.Count(batch, `"task":`) != 1 || !strings.Contains(batch, "allows 1, 3, not 4") {
		c.t.Errorf("a batch with one priority that is no tier: %s", batch)
	}
	schedule := func(want, priority int) string {
		return c.call(want, http.MethodPut, "/admin/schedules/tiered", fmt.Sprintf(`{"cron":"0 0 1 1 *","command":"tiered","priority":%d}`, priority), nil)
	}
	if raw := schedule(http.StatusUnprocessableEntity, 2); !strings.Contains(raw, "priority") {
		c.t.Errorf("a schedule with a priority that is no tier: %s", raw)
	}
	schedule(http.StatusCreated, 3)
}

func retryFollowsTheTopic(c finishedClient) {
	c.topic(http.StatusUnprocessableEntity, "quick", `{"priorityTiers":[0],"maxAttempts":5,"retry":{"policy":"sometimes","baseSeconds":1,"maxSeconds":1}}`)
	c.topic(http.StatusCreated, "quick", `{"priorityTiers":[0],"maxAttempts":5,"retry":{"policy":"fixed","baseSeconds":1,"maxSeconds":1}}`)
	c.create("quick-1", "quick", 5)
	c.create("slow-1", "slow", 5)
	c.claim("quick-1", "quick", 60)
	c.claim("slow-1", "slow", 60)
	if _, delay := c.nack("quick-1", `{"backoff":true}`); delay != 1 {
		c.t.Errorf("nack with backoff on a topic with retry: %d seconds, want 1", delay)
	}
	if _, delay := c.nack("slow-1", `{"backoff":true}`); delay != 3600 {
		c.t.Errorf("nack with backoff without a topic: %d seconds, want 3600", delay)
	}
	c.claim("quick-1", "quick", 1) // the lease runs out
	c.claim("quick-1", "quick", 60)
	c.expectLog("quick-1", "1 nack", "2 lease_expired")
	c.end("quick-1", "result", completedBody)
}

// retentionFollowsTheTopic asks for the cleanup of the tenant, which goes by the
// same rules as the reaper and does not wait half a minute.
func retentionFollowsTheTopic(c finishedClient) {
	c.topic(http.StatusCreated, "brief", `{"priorityTiers":[0],"maxAttempts":1,"retentionSeconds":1,"dlqRetentionSeconds":2147483647}`)
	c.topic(http.StatusCreated, "forgetful", `{"priorityTiers":[0],"maxAttempts":1,"dlqRetentionSeconds":1}`)
	ends := map[string]string{"done": completedBody, "failed": failedBody}
	for _, command := range []string{"brief", "forgetful", "kept"} {
		for kind, body := range ends {
			id := command + "-" + kind
			c.create(id, command, 1)
			c.claim(id, command, 60)
			c.end(id, "result", body)
		}
	}
	gone := []string{"brief-done", "forgetful-failed"}
	deleted := 0
	wait.Until(c.t, wait.DefaultTimeout, "both tasks to have been kept long enough", func() bool {
		var answer struct{ Deleted int }
		c.call(http.StatusOK, http.MethodPost, "/admin/tasks/cleanup", `{}`, &answer)
		deleted += answer.Deleted
		return deleted >= len(gone)
	})
	for _, command := range []string{"brief", "forgetful", "kept"} {
		for kind := range ends {
			id, want := command+"-"+kind, http.StatusOK
			if slices.Contains(gone, id) {
				want = http.StatusNotFound
			}
			c.call(want, http.MethodGet, "/tasks/"+id, "", nil)
			c.call(want, http.MethodGet, "/tasks/"+id+"/result", "", nil)
		}
	}
	c.expectList("brief", "failed", "brief-failed")
	c.expectList("forgetful", "dlq")
	for command, want := range map[string]int64{"brief": 1, "forgetful": 0, "kept": 1} {
		var stats domain.QueueStats
		if c.call(http.StatusOK, http.MethodGet, "/admin/queues/"+command, "", &stats); stats.DLQ != want {
			c.t.Errorf("%s counts %d dead letters, want %d", command, stats.DLQ, want)
		}
	}
}

// taskOf claims the next task of a queue, whatever its ID.
func (c finishedClient) taskOf(command string) domain.Task {
	c.t.Helper()
	var task domain.Task
	c.call(http.StatusOK, http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q],"waitSeconds":20}`, command), &task)
	return task
}

func deadLettersFollowTheTopic(c finishedClient) {
	const topicTo = `{"priorityTiers":[0],"maxAttempts":1,"deadLetterTopicRef":%q}`
	c.topic(http.StatusCreated, "mail", fmt.Sprintf(topicTo, "mail-dlq"))
	c.create("early", "mail", 1)
	c.deliveries("early", "mail")
	c.expectList("mail-dlq", "ready") // nobody has set that topic up

	if raw := c.topic(http.StatusUnprocessableEntity, "mail-dlq", fmt.Sprintf(topicTo, "mail")); !strings.Contains(raw, "leads back to this topic: mail, mail-dlq") {
		c.t.Errorf("a topic that closes a circle: %s", raw)
	}
	c.topic(http.StatusCreated, "mail-dlq", `{"priorityTiers":[5],"maxAttempts":7}`)
	c.call(http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"mail","payload":{"to":"ada"},"taskId":"letter","maxAttempts":2}`, nil)
	c.deliveries("letter", "mail")
	c.expectList("mail", "dlq", "early", "letter")

	copied := c.taskOf("mail-dlq")
	dead, origin := c.task("letter"), copied.DeadLetter
	if copied.Payload != `{"to":"ada"}` || copied.Priority != 5 || copied.MaxAttempts != 7 || copied.ID == "letter" {
		c.t.Errorf("the copy is %+v", copied)
	}
	if origin == nil || origin.TaskID != "letter" || origin.SourceCommand != "mail" || origin.Attempts != 2 || origin.Error != "boom" || !origin.FailedAt.Equal(*dead.FinishedAt) {
		c.t.Errorf("the copy comes from %+v, want %+v", origin, dead)
	}
	c.end(copied.ID, "result", completedBody)
	c.expectList("mail-dlq", "completed", copied.ID)
	c.expectList("mail-dlq", "ready")
	c.expectList("mail", "dlq", "early", "letter")
}

// A topic may have the name of any queue, which is that of a command in lower
// case. One whose name is no label is the policy of its queue and nothing else:
// nobody publishes or subscribes to it.
func aQueueOfAnyNameFollowsItsTopic(c finishedClient) {
	const policy = `{"priorityTiers":[0],"maxAttempts":3,"deadLetterTopicRef":"cs-invoke-dlq"}`
	for name, why := range map[string]string{
		"Cs.Invoke":              "lower case",
		"mail:late":              "subscription's queue",
		"dev-tenant.cs.invoke":   "starts with the tenant",
		strings.Repeat("a", 137): "1 to 136 characters",
	} {
		if raw := c.topic(http.StatusUnprocessableEntity, name, policy); !strings.Contains(raw, `"error":"validation_failed"`) || !strings.Contains(raw, why) {
			c.t.Errorf("a topic with the name %s: %s, want it refused because of %q", name, raw, why)
		}
	}
	c.topic(http.StatusCreated, "cs.invoke", policy)
	c.topic(http.StatusOK, "cs.invoke", policy)
	// Commands that differ in case only share the queue, so one task at a time. A
	// command with the tenant in front has its dead letters under a command that
	// has it too.
	c.topic(http.StatusCreated, "cs-invoke-dlq", `{"priorityTiers":[0],"maxAttempts":1}`)
	for _, task := range []struct{ id, command, deadLetters string }{
		{"dotted", "cs.invoke", "cs-invoke-dlq"},
		{"dotted-upper", "CS.Invoke", "cs-invoke-dlq"},
		{"dotted-tenant", "dev-tenant.cs.invoke", "dev-tenant.cs-invoke-dlq"},
	} {
		if _, created := c.post(http.StatusAccepted, fmt.Sprintf(`"command":%q,"taskId":%q`, task.command, task.id)); created.MaxAttempts != 3 {
			c.t.Errorf("the task %s under %s says %d attempts, want the 3 of the topic", task.id, task.command, created.MaxAttempts)
		}
		if n := c.deliveries(task.id, task.command); n != 3 {
			c.t.Errorf("%s was delivered %d times under %s, want the 3 of the topic", task.id, n, task.command)
		}
		copied := c.taskOf(task.deadLetters)
		if origin := copied.DeadLetter; origin == nil || origin.TaskID != task.id || string(origin.SourceCommand) != task.command {
			c.t.Errorf("the dead letter of %s comes from %+v", task.id, origin)
		}
		c.end(copied.ID, "result", completedBody)
	}

	var stored queuetopic.Topic
	c.call(http.StatusOK, http.MethodGet, "/admin/topics/cs.invoke", "", &stored)
	if stored.TopicName != "cs.invoke" || stored.TopicID != "dev-tenant.cs.invoke" || stored.Policy.MaxAttempts != 3 {
		c.t.Errorf("the stored topic is %+v", stored)
	}
	if raw := c.call(http.StatusOK, http.MethodGet, "/admin/topics", "", nil); !strings.Contains(raw, `"topicName":"cs.invoke"`) {
		c.t.Errorf("the list of the topics has no cs.invoke: %s", raw)
	}

	// It takes no messages, has no subscriptions and gets no dead letters.
	const queueOnly = "policy of a queue only"
	for _, refused := range []struct {
		want         int
		method, path string
		body         string
	}{
		{http.StatusNotFound, http.MethodPost, "/topics/cs.invoke/publish", `{"payload":{}}`},
		{http.StatusUnprocessableEntity, http.MethodPut, "/admin/topics/cs.invoke/subscriptions/billing", `{"priorityTiers":[0],"maxAttempts":5}`},
		{http.StatusUnprocessableEntity, http.MethodGet, "/admin/topics/cs.invoke/subscriptions/billing", ""},
		{http.StatusUnprocessableEntity, http.MethodGet, "/admin/topics/cs.invoke/subscriptions", ""},
	} {
		if raw := c.call(refused.want, refused.method, refused.path, refused.body, nil); !strings.Contains(raw, queueOnly) {
			c.t.Errorf("%s %s: %s, want it to say %q", refused.method, refused.path, raw, queueOnly)
		}
	}
	if raw := c.topic(http.StatusUnprocessableEntity, "other", `{"priorityTiers":[0],"maxAttempts":5,"deadLetterTopicRef":"cs.invoke"}`); !strings.Contains(raw, "deadLetterTopicRef") {
		c.t.Errorf("cs.invoke as a dead-letter topic: %s", raw)
	}
	if raw := c.call(http.StatusNotFound, http.MethodPost, "/topics/no.topic/publish", `{"payload":{}}`, nil); strings.Contains(raw, queueOnly) {
		c.t.Errorf("a publish to a name without a topic: %s", raw)
	}

	c.call(http.StatusNoContent, http.MethodDelete, "/admin/topics/cs.invoke?deletionPolicy=Delete", "", nil)
	if _, task := c.post(http.StatusAccepted, `"command":"cs.invoke","taskId":"after-the-topic"`); task.MaxAttempts != 5 {
		c.t.Errorf("after the topic is gone a task says %d attempts, want the 5 of the server", task.MaxAttempts)
	}
}

// TestRaftDeadLettersAreCopiedOnceAcrossALeaderChange: the copy is a part of the
// commit that dead-letters a task. One made by the leader that goes away is on
// the others, and the next leader makes the one it had no time for.
func TestRaftDeadLettersAreCopiedOnceAcrossALeaderChange(t *testing.T) {
	parallelCluster(t)
	cluster := startUpgraded(t)
	leader := cluster.leader()
	c := newFinishedClient(t, "").at(leader)
	c.topic(http.StatusCreated, "render", `{"priorityTiers":[0],"maxAttempts":1,"deadLetterTopicRef":"render-dlq"}`)
	c.topic(http.StatusCreated, "render-dlq", `{"priorityTiers":[0],"maxAttempts":1}`)
	for i := range 5 {
		id := fmt.Sprintf("before-%d", i)
		c.create(id, "render", 1)
		c.deliveries(id, "render")
	}
	c.create("lost", "render", 1)
	c.claim("lost", "render", 1) // its worker goes away with the leader
	want := []string{"before-0", "before-1", "before-2", "before-3", "before-4", "lost"}

	leader.stop()
	next := cluster.leader()
	origins := func(on finishedClient) []string {
		var ids []string
		for _, copied := range on.list("render-dlq", "ready") {
			if copied.DeadLetter == nil {
				t.Fatalf("a task of the dead-letter topic comes from nowhere: %+v", copied)
			}
			ids = append(ids, copied.DeadLetter.TaskID)
		}
		slices.Sort(ids)
		return ids
	}
	for _, node := range cluster.nodes {
		if node == leader {
			continue
		}
		on := c.at(node)
		wait.Until(t, wait.DefaultTimeout, node.id+" to have every copy", func() bool { return len(origins(on)) >= len(want) })
		if got := origins(on); !slices.Equal(got, want) {
			t.Errorf("%s has copies of %q, want one of each of %q", node.id, got, want)
		}
		on.expectList("render", "dlq", want...)
	}
	c = c.at(next)
	var worked []string
	for range want {
		copied := c.taskOf("render-dlq")
		c.end(copied.ID, "result", completedBody)
		worked = append(worked, copied.DeadLetter.TaskID)
	}
	slices.Sort(worked)
	if !slices.Equal(worked, want) {
		t.Errorf("the next leader hands out copies of %q, want %q", worked, want)
	}
	c.expectList("render-dlq", "ready")
}
