package cluster

import (
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// tenant is somebody who uses everything codeQ stores. A test looks at it before
// a backup and after the restore, and lets it go on with what it had begun.
type tenant struct {
	suite.FinishedClient
	// keys has the task that was created with each key, by the fields that name
	// the key in a request.
	keys map[string]string
	// lines has the tasks of a queue that share a concurrency key, in their
	// order. A worker holds the first one.
	lines map[string][]string
	// published is the answer to the message of the tenant.
	published string
}

// The queues of the tenant, most of them with the task of the same name.
const (
	queueHeld        = "held"
	queueInterrupted = "interrupted"
	queuePaused      = "paused"
	queueAgain       = "again"
	queueRender      = "render"
	queueKeyed       = "keyed"
	queueOrdered     = "in-order"
)

// settle fills a node with one thing of every kind.
func settle(c suite.FinishedClient) *tenant {
	c.T.Helper()
	u := &tenant{FinishedClient: c, lines: map[string][]string{}, keys: map[string]string{
		`"idempotencyKey":"invoice-17"`: "", `"deduplicationKey":"customer-4"`: "",
		`"idempotencyKey":"invoice-17","concurrencyKey":"film-1"`: "",
	}}
	u.Call(http.StatusCreated, http.MethodPut, "/admin/topics/render",
		`{"priorityTiers":[0,3],"maxAttempts":4,"deadLetterTopicRef":"render-dlq","retentionSeconds":86400,"maxConsumers":7}`, nil)
	u.Call(http.StatusCreated, http.MethodPut, "/admin/topics/"+queueOrdered,
		`{"priorityTiers":[0],"maxAttempts":4,"deadLetterTopicRef":"render-dlq","ordered":true}`, nil)
	u.Call(http.StatusCreated, http.MethodPut, "/admin/schedules/yearly",
		`{"cron":"0 0 1 1 *","timezone":"America/Sao_Paulo","command":"yearly","payload":{"full":true},"catchUp":{"policy":"all","max":3},"overlap":"skip"}`, nil)
	u.Call(http.StatusAccepted, http.MethodPost, "/admin/schedules/yearly/run", "", nil)

	// Finished tasks: with a result, after more than one attempt, dead-lettered
	// and cancelled.
	u.Create("done", queueRender, 4)
	u.Claim("done", queueRender, 60)
	u.End("done", "nack", `{"reason":"no disk"}`)
	u.Claim("done", queueRender, 60)
	u.End("done", "result", `{"status":"COMPLETED","result":{"url":"s3://films/1","frames":[1,2,3]}}`)
	u.Create("failed", queueRender, 1)
	u.Claim("failed", queueRender, 60)
	u.End("failed", "result", "{\"status\":\"FAILED\",\"error\":\"the input has no rows\"}")
	u.Create("cancelled", queueRender, 4)
	u.End("cancelled", "cancel", `{"reason":"not needed"}`)

	// Work in progress, with a worker who goes on after the backup and one who
	// is never heard of again.
	u.Create(queueHeld, queueHeld, 4)
	u.Claim(queueHeld, queueHeld, 3600)
	u.Call(http.StatusOK, http.MethodPost, "/tasks/held/progress", `{"progress":{"frame":17}}`, nil)
	u.Create(queueInterrupted, queueInterrupted, 4)
	u.Claim(queueInterrupted, queueInterrupted, 1)

	// Tasks that wait: in a paused queue, for their time, and with every field.
	u.Create(queuePaused, queuePaused, 4)
	u.Call(http.StatusOK, http.MethodPost, "/admin/queues/paused/pause", `{"reason":"bad deploy"}`, nil)
	u.Create(queueAgain, queueAgain, 4)
	u.Call(http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"render","payload":{},"taskId":"delayed","delaySeconds":7200}`, nil)
	u.Call(http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"render","payload":{"film":"1","cut":2.50},"taskId":"waiting","priority":3,
		"webhook":"https://hook:secret@hooks.example.com/done","metadata":{"owner":"billing"},"maxAttempts":3,
		"traceParent":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}`, nil)
	for key := range u.keys {
		u.keys[key] = u.createWith(queueRender, key)
	}
	for _, queue := range []string{queueKeyed, queueOrdered} {
		for range 3 {
			u.lines[queue] = append(u.lines[queue], u.createWith(queue, `"concurrencyKey":"film-1"`))
		}
		u.Claim(u.lines[queue][0], queue, 3600)
	}

	// A message for two subscriptions, of which one is done with it.
	policy := `{"priorityTiers":[0],"maxAttempts":4,"deadLetterTopicRef":"render-dlq"}`
	for _, path := range []string{suite.TopicPath("orders"), suite.SubscriptionPath("orders", "billing"), suite.SubscriptionPath("orders", "audit")} {
		u.Call(http.StatusCreated, http.MethodPut, strings.TrimPrefix(path, "/v1/codeq"), policy, nil)
	}
	u.published = u.publish("order-1")
	u.Claim("order-1:billing", "orders:billing", 60)
	u.End("order-1:billing", "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
	return u
}

// publish gives a message to the topic with the subscriptions.
func (u *tenant) publish(id string) (answer string) {
	u.T.Helper()
	return u.Call(http.StatusAccepted, http.MethodPost, "/topics/orders/publish", `{"messageId":"`+id+`","payload":{"total":12.50}}`, nil)
}

// createWith creates a task with a key and returns its ID.
func (u *tenant) createWith(queue, key string) string {
	u.T.Helper()
	var task domain.Task
	u.Call(http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"`+queue+`","payload":{},`+key+`}`, &task)
	return task.ID
}

// getsNothing checks that a queue has no task for a worker now.
func (u *tenant) getsNothing(queue string) {
	u.T.Helper()
	if status, body := u.Send(http.MethodPost, "/tasks/claim", `{"commands":["`+queue+`"]}`); status != http.StatusNoContent {
		u.T.Errorf("a claim from %s: %d %s", queue, status, body)
	}
}

// sees returns what the node shows the tenant, by the path it asks. The queue of
// the interrupted task changes by itself.
func (u *tenant) sees() map[string]string {
	u.T.Helper()
	// How many tasks wait for their key is counted when a claim looks for one.
	u.getsNothing(queueKeyed)
	u.getsNothing(queueOrdered)
	paths := []string{"/admin/topics/render", "/admin/topics/orders/subscriptions", "/admin/schedules", "/admin/schedules/yearly", "/tasks/done/result"}
	for _, id := range []string{"done", "failed", "cancelled", queueHeld, queuePaused, queueAgain, "delayed", "waiting", "order-1:billing", "order-1:audit"} {
		paths = append(paths, "/tasks/"+id)
	}
	for _, ids := range [][]string{slices.Collect(maps.Values(u.keys)), u.lines[queueKeyed], u.lines[queueOrdered]} {
		for _, id := range ids {
			paths = append(paths, "/tasks/"+id)
		}
	}
	for _, queue := range []string{queueRender, queueHeld, queuePaused, queueAgain, queueKeyed, queueOrdered, "orders:billing", "orders:audit", "yearly"} {
		paths = append(paths, "/admin/queues/"+queue)
		for _, state := range append([]string{"ready", "delayed", "inProgress", "dlq"}, suite.FinishedListings...) {
			paths = append(paths, "/admin/queues/"+queue+"/tasks?state="+state)
		}
	}
	seen := map[string]string{}
	for _, path := range paths {
		seen[path] = u.Call(http.StatusOK, http.MethodGet, path, "", nil)
	}
	return seen
}

// moveOn is what happens at the old node after the backup.
func (u *tenant) moveOn() {
	u.T.Helper()
	u.Claim(queueAgain, queueAgain, 60)
	u.End(queueAgain, "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
	u.Create("later", queueAgain, 4)
}

// goOn checks that everything the tenant had begun before the backup comes to
// its end on the node that was restored.
func (u *tenant) goOn() {
	u.T.Helper()
	// The worker still holds its task, by the lease it had.
	u.End(queueHeld, "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
	// The other one is delivered again when its lease ends, and that is another
	// attempt.
	u.Claim(queueInterrupted, queueInterrupted, 60)
	if task := u.Task(queueInterrupted); task.Attempts != 2 {
		u.T.Errorf("the interrupted task has made %d attempts, want 2", task.Attempts)
	}
	// What was finished after the backup runs again, and what was created after
	// it is not there.
	u.Claim(queueAgain, queueAgain, 60)
	if status, body := u.Send(http.MethodGet, "/tasks/later", ""); status != http.StatusNotFound {
		u.T.Errorf("the task that was created after the backup: %d %s", status, body)
	}
	// A producer that repeats itself gets the task it created.
	for key, id := range u.keys {
		if got := u.createWith(queueRender, key); got != id {
			u.T.Errorf("a create with %s gave task %s, want %s", key, got, id)
		}
	}
	// The queue stays paused until somebody resumes it.
	u.getsNothing(queuePaused)
	u.Call(http.StatusOK, http.MethodPost, "/admin/queues/paused/resume", "", nil)
	u.Claim(queuePaused, queuePaused, 60)
	// The tasks of a key go on one at a time. In an ordered queue the one that a
	// worker gives back comes before the ones that wait behind it.
	for queue, line := range u.lines {
		if queue == queueOrdered {
			u.End(line[0], "nack", `{}`)
			u.Claim(line[0], queue, 60)
		}
		for i, id := range line {
			if i > 0 {
				u.Claim(id, queue, 60)
				u.getsNothing(queue)
			}
			u.End(id, "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
		}
	}
	// A message that was published before is known, and a new one reaches both
	// subscriptions.
	if got := u.publish("order-1"); got != u.published {
		u.T.Errorf("the repeat of a publish was answered %s, want %s", got, u.published)
	}
	u.getsNothing("orders:billing")
	u.Claim("order-1:audit", "orders:audit", 60)
	u.publish("order-2")
	u.Claim("order-2:billing", "orders:billing", 60)
	u.Claim("order-2:audit", "orders:audit", 60)
	// The topic decides about new tasks.
	u.Call(http.StatusBadRequest, http.MethodPost, "/tasks", `{"command":"render","payload":{},"priority":2}`, nil)
}

// withoutRaft is operated for a node that is alone.
func withoutRaft(shards int) func(*node.Settings) {
	return func(cfg *node.Settings) {
		operated(shards)(cfg)
		cfg.Raft = node.RaftSettings{}
	}
}

// saveBackup takes a backup through n and returns the file with it.
func saveBackup(t *testing.T, n *suite.Member) string {
	t.Helper()
	return saveAnswer(t, askForBackup(t, n))
}

// saveAnswer writes the backup that a node sends into a file.
func saveAnswer(t *testing.T, backup backupAnswer) string {
	t.Helper()
	raw, err := io.ReadAll(backup.body)
	if err != nil || backup.status != http.StatusOK {
		t.Fatalf("the backup: %d, %v, %.500s", backup.status, err, raw)
	}
	path := filepath.Join(t.TempDir(), "codeq.tar")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A tenant that uses everything finds everything after the restore, and goes on
// with it, wherever the backup is from and whatever the node becomes with it.
func TestATenantGoesOnAfterARestore(t *testing.T) {
	node.Parallel(t)
	for _, from := range []struct {
		name   string
		shards int
		start  func(t *testing.T, shards int) (*suite.Cluster, *suite.Member)
	}{
		{"one node with three shards", 3, startSingle},
		{"three nodes with two shards", 2, func(t *testing.T, shards int) (*suite.Cluster, *suite.Member) {
			t.Helper()
			c, leader, _ := newLedCluster(t, shards)
			return c.Cluster, leader
		}},
	} {
		old, oldNode := from.start(t, from.shards)
		before := settle(suite.NewFinishedClient(t, oldNode.URL()))
		saw := before.sees()
		oldID := oldNode.Report().ClusterID
		backup := saveBackup(t, oldNode)
		before.moveOn()
		for _, n := range old.Nodes {
			n.Stop()
		}
		for name, change := range map[string]func(shards int) func(*node.Settings){
			"on its own": withoutRaft, "as the first of a cluster": operated,
		} {
			t.Run(from.name+" "+name, func(t *testing.T) {
				c := suite.NewCluster(t)
				n := c.Nodes[0]
				done := restoreInto(t, n, backup)
				c.Start(n, change(from.shards))
				waitLead(n, t)
				if report := n.Report(); report.ClusterID != done.ClusterID || done.ClusterID == oldID || done.Backup.ClusterID != oldID || !report.Formed {
					t.Errorf("the restore says %+v and the node %+v, the old cluster was %s", done, report, oldID)
				}
				after := *before
				after.FinishedClient = suite.NewFinishedClient(t, n.URL())
				after.requireSame(saw)
				after.goOn()
			})
		}
	}
}

// waitLead waits until the node leads every shard it has in a Raft group.
func waitLead(n *suite.Member, t *testing.T) {
	t.Helper()
	wait.Until(t, 20*time.Second, n.ID+" to lead", func() bool {
		return shardsLed(n) == len(n.Status().Groups)
	})
}

// startSingle starts the first node without Raft.
func startSingle(t *testing.T, shards int) (*suite.Cluster, *suite.Member) {
	t.Helper()
	c := suite.NewCluster(t)
	c.Start(c.Nodes[0], withoutRaft(shards))
	return c, c.Nodes[0]
}

// requireSame compares what the tenant sees with what it saw before the backup.
func (u *tenant) requireSame(saw map[string]string) {
	u.T.Helper()
	sees := u.sees()
	for path, want := range saw {
		if got := sees[path]; got != want {
			u.T.Errorf("GET %s\n got %s\nwant %s", path, got, want)
		}
	}
}

// A backup is restored into as many shards as it has. A configuration with
// another number is refused, like that of any other directory.
func TestARestoredDirectoryKeepsItsShards(t *testing.T) {
	node.Parallel(t)
	_, single := startSingle(t, 2)
	backup := saveBackup(t, single)
	c := suite.NewCluster(t)
	restoreInto(t, c.Nodes[0], backup)
	if err := c.TryStart(c.Nodes[0], withoutRaft(1)); err == nil || !says(err.Error(), "was created with numShards 2 and the configuration says 1") {
		t.Fatalf("one shard for a backup of two: %v", err)
	}
	c.Start(c.Nodes[0], withoutRaft(2))
}

// A cluster begins with the node that has the state of the backup. One that
// waits for the others would never serve it.
func TestARestoredNodeHasToFormTheCluster(t *testing.T) {
	node.Parallel(t)
	_, single := startSingle(t, 2)
	backup := saveBackup(t, single)
	c := suite.NewCluster(t)
	restoreInto(t, c.Nodes[0], backup)
	waiting := func(cfg *node.Settings) {
		operated(2)(cfg)
		cfg.Raft.Bootstrap = false
	}
	joining := func(cfg *node.Settings) {
		waiting(cfg)
		cfg.Raft.Join = []string{c.Nodes[1].URL()}
	}
	for with, settings := range map[string]func(*node.Settings){"without raft.bootstrap": waiting, "with raft.join": joining} {
		if err := c.TryStart(c.Nodes[0], settings); err == nil || !says(err.Error(), "holds the state of a backup", "raft.bootstrap") {
			t.Fatalf("a start %s: %v, want that it holds the state of a backup", with, err)
		}
	}
	// It has changed nothing.
	c.Start(c.Nodes[0], operated(2))
	waitLead(c.Nodes[0], t)
	c.WaitWrites()
	// The setting is for the first start only, as for any cluster.
	c.Restart(c.Nodes[0], waiting)
	waitLead(c.Nodes[0], t)
}
