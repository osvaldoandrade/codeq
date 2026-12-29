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

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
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

// TestRaftPoliciesStartWithTheClusterVersion: while a member runs the release
// before, topics are what that release accepts, and what they say changes
// nothing. Once the member is upgraded, the same topics apply by themselves.
func TestRaftPoliciesStartWithTheClusterVersion(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	cluster := newVersionCluster(t)
	cluster.allowed = []string{"priorityTiers"} // the release before takes a 10
	last := cluster.nodes[2]
	// The setting that v0.6.0 needs to have topics in a Raft cluster.
	withTopics := func(cfg *config.Config) { cfg.Raft.TopicCatalogProtocol = "v1" }
	cluster.start(cluster.nodes[1], current, withTopics)
	cluster.start(last, buildOnly, withTopics)
	cluster.start(cluster.nodes[0], current, withTopics)
	c := newFinishedClient(t, "").at(cluster.leader())
	for policy, want := range map[string]struct {
		status int
		says   string
	}{
		`{"priorityTiers":[0],"maxAttempts":1}`:                                                        {http.StatusUnprocessableEntity, "deadLetterTopicRef"},
		`{"priorityTiers":[0],"maxAttempts":1,"deadLetterTopicRef":"later","dlqRetentionSeconds":60}`:  {http.StatusServiceUnavailable, "queue-policy needs cluster version 2 and the cluster is at 0"},
		`{"priorityTiers":[3,10],"maxAttempts":1,"deadLetterTopicRef":"render-dlq","maxConsumers":10}`: {http.StatusCreated, `"priorityTiers":[3,10]`},
	} {
		if raw := c.topic(want.status, "render", policy); !strings.Contains(raw, want.says) {
			t.Errorf("%s: %s, want %s", policy, raw, want.says)
		}
	}
	// v0.6.0 stores a circle.
	c.topic(http.StatusCreated, "render-dlq", `{"priorityTiers":[0],"maxAttempts":1,"deadLetterTopicRef":"render"}`)
	if _, task := c.post(http.StatusAccepted, `"command":"render","taskId":"as-before","priority":1`); task.MaxAttempts != 5 || task.Priority != 1 {
		t.Errorf("the task is %+v; want it as if there were no topic", task)
	}
	var claimed domain.Task
	c.call(http.StatusOK, http.MethodPost, "/tasks/claim", `{"commands":["render"]}`, &claimed)
	c.end("as-before", "result", failedBody)
	c.expectList("render", "dlq", "as-before")
	c.expectList("render-dlq", "ready")

	cluster.restart(last, current, withTopics)
	cluster.waitVersion(clusterversion.Build().Max)
	c = c.at(cluster.leader())
	if raw, _ := c.post(http.StatusBadRequest, `"command":"render","priority":1`); !strings.Contains(raw, "allows 3, 10, not 1") {
		t.Errorf("a priority that is no tier: %s", raw)
	}
	if _, task := c.post(http.StatusAccepted, `"command":"render","taskId":"by-topic","priority":3`); task.MaxAttempts != 1 {
		t.Errorf("the task has %d attempts, want the one of its topic", task.MaxAttempts)
	}
	if n := c.deliveries("by-topic", "render"); n != 1 {
		t.Errorf("delivered %d times, want once", n)
	}
	copied := c.taskOf("render-dlq")
	if copied.DeadLetter == nil || copied.DeadLetter.TaskID != "by-topic" {
		t.Errorf("the dead-letter topic got %+v, want the copy of the task that failed since", copied)
	}
	c.end(copied.ID, "result", failedBody)
	c.expectList("render-dlq", "dlq", copied.ID)
	c.expectList("render-dlq", "ready")
	c.expectList("render", "ready") // the circle ends where the payload has been
	c.expectList("render", "dlq", "as-before", "by-topic")
}

// TestCopiedDeadLettersNotifySubscriptions: every task of a dead-letter topic
// comes from the server itself, so without this a subscription of it would
// never be called.
func TestCopiedDeadLettersNotifySubscriptions(t *testing.T) {
	s := newBindingSuite(t)
	for name, policy := range map[string]map[string]any{
		"alerting":     {"priorityTiers": []int{0}, "maxAttempts": 1, "deadLetterTopicRef": "alerting-dlq"},
		"alerting-dlq": {"priorityTiers": []int{0}, "maxAttempts": 1},
	} {
		s.expect(s.call(http.MethodPut, pathAdmin+"/topics/"+name, staticProducerTok, policy), http.StatusCreated, "", "topic "+name)
	}
	copied, other := newHookReceiver(t), newHookReceiver(t)
	s.subscribeE2E(staticWorkerTok, copied.url, "alerting-dlq")
	s.subscribeE2E(staticWorkerTok, other.url, "elsewhere-dlq")
	id := s.accountedTask("alerting", nil)
	s.deliver("alerting", id, 1, 0)
	s.giveBack("nack", id, map[string]any{}, `{"status":"dlq","delaySeconds":0}`)
	wait.Until(t, wait.DefaultTimeout, "the subscription to be called", func() bool { return copied.hits.Load() == 1 })
	if n := other.hits.Load(); n != 0 {
		t.Errorf("the subscription of another queue was called %d times", n)
	}
}
