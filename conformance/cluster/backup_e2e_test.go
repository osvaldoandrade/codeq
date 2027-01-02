package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// operated gives a node shards shards, and its token the scope of the operator.
func operated(shards int) func(*node.Settings) {
	return func(cfg *node.Settings) {
		cfg.ProducerAuthConfig = json.RawMessage(`{"token":"dev-token","subject":"operator","scopes":["codeq:operator"],"raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`)
		persistence := map[string]any{}
		if err := json.Unmarshal(cfg.PersistenceConfig, &persistence); err != nil {
			panic(err)
		}
		persistence["numShards"] = shards
		cfg.PersistenceConfig, _ = json.Marshal(persistence)
	}
}

// newLedCluster starts three nodes, and the first one leads every shard.
func newLedCluster(t *testing.T, shards int) (c *memberCluster, leader, follower *suite.Member) {
	t.Helper()
	c = newMemberCluster(t, shards, lastingLead)
	return c, c.leadsAll(c.Nodes[0]), c.Nodes[1]
}

// producers create tasks until they are stopped, and remember when each was
// acknowledged.
type producers struct {
	mu    sync.Mutex
	acked map[string]time.Time
	stop  func()
}

// startProducers creates tasks through each of the nodes at once.
func startProducers(t *testing.T, nodes ...*suite.Member) *producers {
	t.Helper()
	l := &producers{acked: map[string]time.Time{}}
	ctx, cancel := context.WithCancel(context.Background())
	var producers sync.WaitGroup
	for _, n := range nodes {
		producers.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				var created domain.Task
				status, _ := suite.DoJSON(t, context.Background(), http.MethodPost, n.URL()+"/v1/codeq/tasks", "dev-token",
					map[string]any{"command": "GENERATE_MASTER", "payload": map[string]any{"from": n.ID, "n": i}}, &created)
				if status == http.StatusAccepted {
					l.mu.Lock()
					l.acked[created.ID] = time.Now()
					l.mu.Unlock()
				}
			}
		})
	}
	l.stop = func() { cancel(); producers.Wait() }
	t.Cleanup(l.stop)
	return l
}

// before returns the tasks that were acknowledged before at.
func (l *producers) before(at time.Time) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var ids []string
	for id, acked := range l.acked {
		if acked.Before(at) {
			ids = append(ids, id)
		}
	}
	return ids
}

// backupAnswer is the answer to a request for a backup, before its body is read.
type backupAnswer struct {
	status      int
	contentType string
	requestID   string
	body        io.ReadCloser
}

// askForBackup sends the request for a backup.
func askForBackup(t *testing.T, n *suite.Member) backupAnswer {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, n.URL()+"/v1/codeq/admin/cluster/backup", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return backupAnswer{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), requestID: resp.Header.Get("X-Request-Id"), body: resp.Body}
}

// refusedBackup asks for a backup that n refuses, and returns the answer.
func refusedBackup(t *testing.T, n *suite.Member, want *domain.Error) map[string]any {
	t.Helper()
	resp := askForBackup(t, n)
	raw, err := io.ReadAll(resp.body)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{}
	_ = json.Unmarshal(raw, &body)
	suite.ExpectDocumentedError(t, resp.status, body, string(raw), "a backup")
	if body["error"] != want.Code {
		t.Fatalf("a backup: %d %.500s, want %s", resp.status, raw, want.Code)
	}
	return body
}

// A backup of a cluster that takes writes has a manifest and a stream per shard,
// and every task that was acknowledged before the capture, whichever node is
// asked for it.
func TestBackupOfALiveCluster(t *testing.T) {
	node.Parallel(t)
	const shards = 2
	c, _, _ := newLedCluster(t, shards)
	id := c.WaitFormed()
	l := startProducers(t, c.Nodes...)
	for _, n := range c.Nodes {
		start := time.Now()
		wait.Until(t, time.Minute, "some tasks since the last backup", func() bool {
			return len(l.before(time.Now()))-len(l.before(start)) >= 50
		})
		c.leadsAll(c.Nodes[0])
		resp := askForBackup(t, n)
		if resp.status != http.StatusOK || resp.contentType != "application/x-tar" {
			body, _ := io.ReadAll(resp.body)
			t.Fatalf("a backup through %s: %d %.500s", n.ID, resp.status, body)
		}
		got := readArchive(t, resp.body)
		if got.ClusterID != id || got.DataFormatVersion != n.Report().DataFormat ||
			got.NumShards != shards || got.CreatedBy.Version == "" {
			t.Fatalf("manifest %+v", got.manifest)
		}
		for i, s := range got.Shards {
			if s.AppliedIndex == 0 || s.Term == 0 || s.CapturedAt.Before(start) || s.CapturedAt.After(time.Now()) {
				t.Fatalf("shard %d of the manifest: %+v", i, s)
			}
		}
		acknowledged := l.before(got.CapturedAt())
		for _, task := range acknowledged {
			if !got.hasTask(task) {
				t.Errorf("task %s was acknowledged before the capture and is not in the archive", task)
			}
		}
		t.Logf("through %s: %d tasks acknowledged before the capture, %d bytes", n.ID, len(acknowledged), got.Bytes())
	}
}

func TestBackupOfANodeWithoutRaft(t *testing.T) {
	node.Parallel(t)
	c := suite.NewCluster(t)
	n := c.Nodes[0]
	c.Start(n, func(cfg *node.Settings) {
		operated(3)(cfg)
		cfg.Raft = node.RaftSettings{}
	})
	l := startProducers(t, n)
	wait.Until(t, suite.Patience, "some tasks", func() bool { return len(l.before(time.Now())) >= 50 })
	got := readArchive(t, askForBackup(t, n).body)
	if got.NumShards != 3 || got.ClusterID != n.Report().ClusterID || got.Shards[0].AppliedIndex != 0 {
		t.Fatalf("manifest %+v", got.manifest)
	}
	for _, task := range l.before(got.CapturedAt()) {
		if !got.hasTask(task) {
			t.Errorf("task %s was acknowledged before the capture and is not in the archive", task)
		}
	}
}

// fill puts size bytes into the store, more than the sockets between a node and a client
// take. They are the payloads of tasks that nobody claims.
func fill(t *testing.T, leader *suite.Member, size int) {
	t.Helper()
	const each = 900 << 10 // a request can have a little more
	payload := strings.Repeat("0123456789abcdef", each/16)
	for range size/each + 1 {
		if status, answer := suite.DoJSON(t, t.Context(), http.MethodPost, leader.URL()+"/v1/codeq/tasks", "dev-token",
			map[string]any{"command": "FILLER", "payload": payload}, nil); status != http.StatusAccepted {
			t.Fatalf("a task of %d bytes: %d %.500s", each, status, answer)
		}
	}
}

// backupRecords returns what the audit trail of a node says about backups, the newest
// record first.
func backupRecords(t *testing.T, n *suite.Member) []adminclient.AuditRecord {
	t.Helper()
	var page auditPage
	path := "/v1/codeq/admin/audit?allTenants=true&action=" + string("cluster.backup")
	if status, body := suite.DoJSON(t, context.Background(), http.MethodGet, n.URL()+path, "dev-token", nil, &page); status != http.StatusOK {
		t.Fatalf("read the audit trail of %s: %d %s", n.ID, status, body)
	}
	return page.Records
}

// Nobody can take back a backup that has left the cluster. So its record is written
// before the first byte is sent, and says in the end whether all of it was, or how
// much. It is one record, on every node, also for a request that a follower passed on
// and for a client that left in the middle.
func TestABackupIsOnRecordBeforeItIsSent(t *testing.T) {
	node.Parallel(t)
	c, leader, follower := newLedCluster(t, 2)
	fill(t, leader, 40<<20)
	expect := func(records []adminclient.AuditRecord, i int, answer backupAnswer, outcome string, code string) adminclient.AuditRecord {
		t.Helper()
		if len(records) <= i {
			t.Fatalf("the trail has %+v, want another record", records)
		}
		r := records[i]
		if r.Outcome != outcome || r.Code != code || r.RequestID != answer.requestID || r.RequestID == "" ||
			r.Actor != "ops" || r.TenantID != "dev-tenant" || r.Target != "" {
			t.Fatalf("record %+v, want %s %q for the request %s", r, outcome, code, answer.requestID)
		}
		return r
	}

	left := askForBackup(t, follower)
	if _, err := io.ReadFull(left.body, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	begun := expect(backupRecords(t, leader), 0, left, "unknown", "")
	second := askForBackup(t, leader)
	expect(backupRecords(t, leader), 0, second, "refused", domain.ErrBackupInProgress.Code)
	_ = left.body.Close()
	var records []adminclient.AuditRecord
	wait.Until(t, suite.Patience, "the record of the backup whose client left to have an end", func() bool {
		records = backupRecords(t, leader)
		return len(records) == 2 && records[1].Outcome != "unknown"
	})
	ended := expect(records, 1, left, "partial", "")
	if shards, sent := howMuch(ended); shards > 1 || sent < 1 || sent >= 40<<20 || ended.ID != begun.ID || !ended.At.Equal(begun.At) {
		t.Fatalf("the backup began as %+v and ended as %+v", begun, ended)
	}

	whole := askForBackup(t, follower)
	counted := &countingReader{r: whole.body}
	got := readArchive(t, counted)
	wait.Until(t, suite.Patience, "every node to have the record of the whole backup", func() bool {
		for _, n := range c.Nodes {
			if records = backupRecords(t, n); len(records) != 3 || records[0].Outcome == "unknown" {
				return false
			}
		}
		return true
	})
	last := expect(records, 0, whole, "succeeded", "")
	if shards, sent := howMuch(last); shards != 2 || sent != counted.n {
		t.Fatalf("the trail counts %d shards and %d bytes, and the client got %d bytes of 2 shards", shards, sent, counted.n)
	}
	// The backup has the records of those before it, and none of itself.
	if !got.hasRecord(ended) || got.hasRecord(last) {
		t.Fatalf("the backup has the record of the one before: %t, of itself: %t", got.hasRecord(ended), got.hasRecord(last))
	}
}

// howMuch is how many shards and bytes were sent, as the record of a backup has it.
func howMuch(r adminclient.AuditRecord) (shards, sent int64) {
	s, _ := r.Detail["shards"].(float64)
	b, _ := r.Detail["bytes"].(float64)
	return int64(s), int64(b)
}

// hasRecord reports whether the backup has a record of the audit trail.
func (c content) hasRecord(r adminclient.AuditRecord) bool {
	c.t.Helper()
	return slices.ContainsFunc(backupRecords(c.t, c.opened), func(held adminclient.AuditRecord) bool { return held.ID == r.ID })
}

// countingReader counts what is read.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// A client that does not read its backup holds up nobody but the next backup,
// and that one only until the client leaves.
func TestABackupNobodyReads(t *testing.T) {
	node.Parallel(t)
	_, leader, follower := newLedCluster(t, 1)
	fill(t, leader, 40<<20)
	for name, asked := range map[string]*suite.Member{"from the leader": leader, "through a follower": follower} {
		t.Run(name, func(t *testing.T) {
			resp := askForBackup(t, asked)
			if _, err := io.ReadFull(resp.body, make([]byte, 1<<20)); resp.status != http.StatusOK || err != nil {
				t.Fatalf("the backup begins with %d and %v", resp.status, err)
			}
			refusedBackup(t, leader, domain.ErrBackupInProgress)
			refusedBackup(t, follower, domain.ErrBackupInProgress)
			for i := range 50 {
				if status, body := suite.DoJSON(t, context.Background(), http.MethodPost, asked.URL()+"/v1/codeq/tasks", "dev-token",
					map[string]any{"command": "GENERATE_MASTER", "payload": i}, nil); status != http.StatusAccepted {
					t.Fatalf("a create during the backup: %d %s", status, body)
				}
			}
			_ = resp.body.Close()
			wait.Until(t, suite.Patience, "the next backup to begin", func() bool {
				next := askForBackup(t, asked)
				defer func() { _ = next.body.Close() }()
				return next.status == http.StatusOK
			})
			// The one that began is let go as well.
			wait.Until(t, suite.Patience, "a whole backup", func() bool {
				next := askForBackup(t, asked)
				if next.status != http.StatusOK {
					return false
				}
				if err := verify(t, next.body); err != nil {
					t.Fatalf("the backup after it: %v", err)
				}
				return true
			})
		})
	}
}

// split ends one node until the two others have shared the groups between them. That node gets
// the lead of all groups back before, which it does only when it has all that it has missed. It
// would lose every election to the next one otherwise.
func (c *memberCluster) split() {
	c.T.Helper()
	first := c.leaderOf(0, c.Nodes...)
	for range 20 {
		leader := c.leaderOf(0, c.Nodes...)
		if leader != c.leaderOf(1, c.Nodes...) {
			wait.Until(c.T, suite.Patience, "every node to know both leaders", func() bool {
				return !slices.ContainsFunc(c.Nodes, func(n *suite.Member) bool {
					groups := n.Status().Groups
					return len(groups) != c.shards || slices.ContainsFunc(groups, func(g node.Standing) bool { return !g.HasLeader })
				})
			})
			return
		}
		if leader != first {
			c.change(leader, http.MethodPost, "/v1/codeq/admin/cluster/transfer", map[string]string{"to": first.ID})
		}
		first.Kill()
		left := without(c.Cluster, first)
		for group := range c.shards {
			c.leaderOf(group, left...)
		}
		c.Start(first, c.configured(first, nil))
	}
	c.T.Fatal("one node wins every election")
}

func TestABackupNeedsOneLeader(t *testing.T) {
	node.Parallel(t)
	together := false
	c := newMemberCluster(t, 2, func(cfg *node.Settings) { cfg.Raft.KeepLeadersTogether = &together })
	c.split()
	var leaders []string
	for _, n := range c.Nodes {
		body := refusedBackup(t, n, domain.ErrLeadershipSplit)
		leaders = append(leaders, fmt.Sprint(body["leaders"]))
	}
	if want := leaders[0]; leaders[1] != want || leaders[2] != want || !strings.Contains(want, "nodeId") {
		t.Fatalf("the nodes name the leaders %q", leaders)
	}
}
