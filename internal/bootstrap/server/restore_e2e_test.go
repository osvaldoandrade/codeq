package server

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/restore"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// tenant is somebody who uses everything codeQ stores. A test looks at it before
// a backup and after the restore, and lets it go on with what it had begun.
type tenant struct {
	finishedClient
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
func settle(c finishedClient) *tenant {
	c.t.Helper()
	u := &tenant{finishedClient: c, lines: map[string][]string{}, keys: map[string]string{
		`"idempotencyKey":"invoice-17"`: "", `"deduplicationKey":"customer-4"`: "",
		`"idempotencyKey":"invoice-17","concurrencyKey":"film-1"`: "",
	}}
	u.call(http.StatusCreated, http.MethodPut, "/admin/topics/render",
		`{"priorityTiers":[0,3],"maxAttempts":4,"deadLetterTopicRef":"render-dlq","retentionSeconds":86400,"maxConsumers":7}`, nil)
	u.call(http.StatusCreated, http.MethodPut, "/admin/topics/"+queueOrdered,
		`{"priorityTiers":[0],"maxAttempts":4,"deadLetterTopicRef":"render-dlq","ordered":true}`, nil)
	u.call(http.StatusCreated, http.MethodPut, "/admin/schedules/yearly",
		`{"cron":"0 0 1 1 *","timezone":"America/Sao_Paulo","command":"yearly","payload":{"full":true},"catchUp":{"policy":"all","max":3},"overlap":"skip"}`, nil)
	u.call(http.StatusAccepted, http.MethodPost, "/admin/schedules/yearly/run", "", nil)

	// Finished tasks: with a result, after more than one attempt, dead-lettered
	// and cancelled.
	u.create("done", queueRender, 4)
	u.claim("done", queueRender, 60)
	u.end("done", "nack", `{"reason":"no disk"}`)
	u.claim("done", queueRender, 60)
	u.end("done", "result", `{"status":"COMPLETED","result":{"url":"s3://films/1","frames":[1,2,3]}}`)
	u.create("failed", queueRender, 1)
	u.claim("failed", queueRender, 60)
	u.end("failed", "result", failedBody)
	u.create("cancelled", queueRender, 4)
	u.end("cancelled", "cancel", `{"reason":"not needed"}`)

	// Work in progress, with a worker who goes on after the backup and one who
	// is never heard of again.
	u.create(queueHeld, queueHeld, 4)
	u.claim(queueHeld, queueHeld, 3600)
	u.call(http.StatusOK, http.MethodPost, "/tasks/held/progress", `{"progress":{"frame":17}}`, nil)
	u.create(queueInterrupted, queueInterrupted, 4)
	u.claim(queueInterrupted, queueInterrupted, 1)

	// Tasks that wait: in a paused queue, for their time, and with every field.
	u.create(queuePaused, queuePaused, 4)
	u.call(http.StatusOK, http.MethodPost, "/admin/queues/paused/pause", `{"reason":"bad deploy"}`, nil)
	u.create(queueAgain, queueAgain, 4)
	u.call(http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"render","payload":{},"taskId":"delayed","delaySeconds":7200}`, nil)
	u.call(http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"render","payload":{"film":"1","cut":2.50},"taskId":"waiting","priority":3,
		"webhook":"https://hook:secret@hooks.example.com/done","metadata":{"owner":"billing"},"maxAttempts":3,
		"traceParent":"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}`, nil)
	for key := range u.keys {
		u.keys[key] = u.createWith(queueRender, key)
	}
	for _, queue := range []string{queueKeyed, queueOrdered} {
		for range 3 {
			u.lines[queue] = append(u.lines[queue], u.createWith(queue, `"concurrencyKey":"film-1"`))
		}
		u.claim(u.lines[queue][0], queue, 3600)
	}

	// A message for two subscriptions, of which one is done with it.
	policy := `{"priorityTiers":[0],"maxAttempts":4,"deadLetterTopicRef":"render-dlq"}`
	for _, path := range []string{topicPath(fanTopic), subscriptionPath(fanTopic, fanBilling), subscriptionPath(fanTopic, fanAudit)} {
		u.call(http.StatusCreated, http.MethodPut, strings.TrimPrefix(path, "/v1/codeq"), policy, nil)
	}
	u.published = u.publish("order-1")
	u.claim("order-1:"+fanBilling, fanQueue, 60)
	u.end("order-1:"+fanBilling, "result", completedBody)
	return u
}

// publish gives a message to the topic with the subscriptions.
func (u *tenant) publish(id string) (answer string) {
	u.t.Helper()
	return u.call(http.StatusAccepted, http.MethodPost, "/topics/"+fanTopic+"/publish", `{"messageId":"`+id+`","payload":{"total":12.50}}`, nil)
}

// createWith creates a task with a key and returns its ID.
func (u *tenant) createWith(queue, key string) string {
	u.t.Helper()
	var task domain.Task
	u.call(http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"`+queue+`","payload":{},`+key+`}`, &task)
	return task.ID
}

// getsNothing checks that a queue has no task for a worker now.
func (u *tenant) getsNothing(queue string) {
	u.t.Helper()
	if status, body := u.send(http.MethodPost, "/tasks/claim", `{"commands":["`+queue+`"]}`); status != http.StatusNoContent {
		u.t.Errorf("a claim from %s: %d %s", queue, status, body)
	}
}

// sees returns what the node shows the tenant, by the path it asks. The queue of
// the interrupted task changes by itself.
func (u *tenant) sees() map[string]string {
	u.t.Helper()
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
	for _, queue := range []string{queueRender, queueHeld, queuePaused, queueAgain, queueKeyed, queueOrdered, fanQueue, fanAuditQueue, "yearly"} {
		paths = append(paths, "/admin/queues/"+queue)
		for _, state := range append([]string{keyReady, "delayed", keyInProgress, "dlq"}, finishedListings...) {
			paths = append(paths, "/admin/queues/"+queue+"/tasks?state="+state)
		}
	}
	seen := map[string]string{}
	for _, path := range paths {
		seen[path] = u.call(http.StatusOK, http.MethodGet, path, "", nil)
	}
	return seen
}

// moveOn is what happens at the old node after the backup.
func (u *tenant) moveOn() {
	u.t.Helper()
	u.claim(queueAgain, queueAgain, 60)
	u.end(queueAgain, "result", completedBody)
	u.create("later", queueAgain, 4)
}

// goOn checks that everything the tenant had begun before the backup comes to
// its end on the node that was restored.
func (u *tenant) goOn() {
	u.t.Helper()
	// The worker still holds its task, by the lease it had.
	u.end(queueHeld, "result", completedBody)
	// The other one is delivered again when its lease ends, and that is another
	// attempt.
	u.claim(queueInterrupted, queueInterrupted, 60)
	if task := u.task(queueInterrupted); task.Attempts != 2 {
		u.t.Errorf("the interrupted task has made %d attempts, want 2", task.Attempts)
	}
	// What was finished after the backup runs again, and what was created after
	// it is not there.
	u.claim(queueAgain, queueAgain, 60)
	if status, body := u.send(http.MethodGet, "/tasks/later", ""); status != http.StatusNotFound {
		u.t.Errorf("the task that was created after the backup: %d %s", status, body)
	}
	// A producer that repeats itself gets the task it created.
	for key, id := range u.keys {
		if got := u.createWith(queueRender, key); got != id {
			u.t.Errorf("a create with %s gave task %s, want %s", key, got, id)
		}
	}
	// The queue stays paused until somebody resumes it.
	u.getsNothing(queuePaused)
	u.call(http.StatusOK, http.MethodPost, "/admin/queues/paused/resume", "", nil)
	u.claim(queuePaused, queuePaused, 60)
	// The tasks of a key go on one at a time. In an ordered queue the one that a
	// worker gives back comes before the ones that wait behind it.
	for queue, line := range u.lines {
		if queue == queueOrdered {
			u.end(line[0], "nack", `{}`)
			u.claim(line[0], queue, 60)
		}
		for i, id := range line {
			if i > 0 {
				u.claim(id, queue, 60)
				u.getsNothing(queue)
			}
			u.end(id, "result", completedBody)
		}
	}
	// A message that was published before is known, and a new one reaches both
	// subscriptions.
	if got := u.publish("order-1"); got != u.published {
		u.t.Errorf("the repeat of a publish was answered %s, want %s", got, u.published)
	}
	u.getsNothing(fanQueue)
	u.claim("order-1:"+fanAudit, fanAuditQueue, 60)
	u.publish("order-2")
	u.claim("order-2:"+fanBilling, fanQueue, 60)
	u.claim("order-2:"+fanAudit, fanAuditQueue, 60)
	// The topic decides about new tasks.
	u.call(http.StatusBadRequest, http.MethodPost, "/tasks", `{"command":"render","payload":{},"priority":2}`, nil)
}

// withoutRaft is operated for a node that is alone.
func withoutRaft(shards int) func(*config.Config) {
	return func(cfg *config.Config) {
		operated(shards)(cfg)
		cfg.Raft = config.RaftConfig{}
	}
}

// saveBackup takes a backup through n and returns the file with it.
func saveBackup(t *testing.T, n *versionNode) string {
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

// restoreInto writes the backup into the directory of n, which is empty.
func restoreInto(t *testing.T, n *versionNode, from string) restore.Result {
	t.Helper()
	done, err := restore.Run(t.Context(), restore.Options{
		From: from, DataDir: n.dir, Build: "test", Versions: buildVersions(), Sizes: testSizing(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return done
}

// requireNoTrace checks that nothing in the stores of n names the old cluster or
// one of its nodes, but for the mark that says where the state is from.
func requireNoTrace(t *testing.T, n *versionNode, shards int, old *versionCluster, oldID string) {
	t.Helper()
	traces := []string{oldID}
	for id, address := range old.raftPeers {
		traces = append(traces, id, address, old.httpPeers[id])
	}
	for shard := range shards {
		editRaw(t, datadir.ShardPath(n.dir, shards, shard), func(db *pebbledb.DB) error {
			entries, err := db.NewIter(nil)
			if err != nil {
				return err
			}
			for entries.First(); entries.Valid(); entries.Next() {
				if string(entries.Key()) == "local/marker" {
					continue
				}
				for _, trace := range traces {
					if bytes.Contains(entries.Key(), []byte(trace)) || bytes.Contains(entries.Value(), []byte(trace)) {
						t.Errorf("shard %d: %q holds %q of the old cluster", shard, entries.Key(), trace)
					}
				}
			}
			return errors.Join(entries.Error(), entries.Close())
		})
	}
}

// A tenant that uses everything finds everything after the restore, and goes on
// with it, wherever the backup is from and whatever the node becomes with it.
func TestATenantGoesOnAfterARestore(t *testing.T) {
	parallelCluster(t)
	for _, from := range []struct {
		name   string
		shards int
		start  func(t *testing.T, shards int) (*versionCluster, *versionNode)
	}{
		{"one node with three shards", 3, startSingle},
		{"three nodes with two shards", 2, func(t *testing.T, shards int) (*versionCluster, *versionNode) {
			t.Helper()
			c, leader, _ := newLedCluster(t, shards)
			return c.versionCluster, leader
		}},
	} {
		old, oldNode := from.start(t, from.shards)
		before := settle(newFinishedClient(t, oldNode.server.URL))
		saw := before.sees()
		oldID := oldNode.app.ClusterReport().ClusterID
		backup := saveBackup(t, oldNode)
		before.moveOn()
		for _, n := range old.nodes {
			n.stop()
		}
		for name, change := range map[string]func(shards int) func(*config.Config){
			"on its own": withoutRaft, "as the first of a cluster": operated,
		} {
			t.Run(from.name+" "+name, func(t *testing.T) {
				c := newVersionCluster(t)
				n := c.nodes[0]
				done := restoreInto(t, n, backup)
				requireNoTrace(t, n, from.shards, old, oldID)
				c.start(n, current, change(from.shards))
				n.waitLead(t)
				if report := n.app.ClusterReport(); report.ClusterID != done.ClusterID || done.ClusterID == oldID || done.Backup.ClusterID != oldID ||
					report.Current != clusterversion.Build().Max {
					t.Errorf("the restore says %+v and the node %+v, the old cluster was %s", done, report, oldID)
				}
				after := *before
				after.finishedClient = newFinishedClient(t, n.server.URL)
				after.requireSame(saw)
				after.goOn()
			})
		}
	}
}

// waitLead waits until the node leads every shard it has in a Raft group.
func (n *versionNode) waitLead(t *testing.T) {
	t.Helper()
	wait.Until(t, 20*time.Second, n.id+" to lead", func() bool {
		return !slices.ContainsFunc(n.app.RaftGroups, func(g RaftGroupStatus) bool { return !g.IsLeader() })
	})
}

// startSingle starts the first node without Raft.
func startSingle(t *testing.T, shards int) (*versionCluster, *versionNode) {
	t.Helper()
	c := newVersionCluster(t)
	c.start(c.nodes[0], current, withoutRaft(shards))
	return c, c.nodes[0]
}

// requireSame compares what the tenant sees with what it saw before the backup.
func (u *tenant) requireSame(saw map[string]string) {
	u.t.Helper()
	sees := u.sees()
	for path, want := range saw {
		if got := sees[path]; got != want {
			u.t.Errorf("GET %s\n got %s\nwant %s", path, got, want)
		}
	}
}

// A backup is restored into as many shards as it has. A configuration with
// another number is refused, like that of any other directory.
func TestARestoredDirectoryKeepsItsShards(t *testing.T) {
	_, single := startSingle(t, 2)
	backup := saveBackup(t, single)
	c := newVersionCluster(t)
	restoreInto(t, c.nodes[0], backup)
	var shards *datadir.ShardCountError
	if err := c.tryStart(c.nodes[0], current, withoutRaft(1)); !errors.As(err, &shards) || shards.Created != 2 || shards.Configured != 1 {
		t.Fatalf("one shard for a backup of two: %v", err)
	}
	c.start(c.nodes[0], current, withoutRaft(2))
}

// A cluster begins with the node that has the state of the backup. One that
// waits for the others would never serve it.
func TestARestoredNodeHasToFormTheCluster(t *testing.T) {
	parallelCluster(t)
	_, single := startSingle(t, 2)
	backup := saveBackup(t, single)
	c := newVersionCluster(t)
	restoreInto(t, c.nodes[0], backup)
	waiting := func(cfg *config.Config) {
		operated(2)(cfg)
		cfg.Raft.Bootstrap = false
	}
	joining := func(cfg *config.Config) {
		waiting(cfg)
		cfg.Raft.Join = []string{c.nodes[1].server.URL}
	}
	var restored *raftpkg.RestoredError
	for with, settings := range map[string]func(*config.Config){"without raft.bootstrap": waiting, "with raft.join": joining} {
		if err := c.tryStart(c.nodes[0], current, settings); !errors.As(err, &restored) || !strings.Contains(err.Error(), "raft.bootstrap") {
			t.Fatalf("a start %s: %v, want a RestoredError", with, err)
		}
	}
	// It has changed nothing.
	c.start(c.nodes[0], current, operated(2))
	c.nodes[0].waitLead(t)
	c.waitWrites()
	// The setting is for the first start only, as for any cluster.
	c.restart(c.nodes[0], current, waiting)
	c.nodes[0].waitLead(t)
}
