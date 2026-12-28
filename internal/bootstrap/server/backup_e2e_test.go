package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	pathBackup  = pathAdmin + "/cluster/backup"
	takesBackup = http.MethodPost + " " + pathBackup
)

// operated gives a node shards shards, and its token the scope of the operator.
func operated(shards int) func(*config.Config) {
	return func(cfg *config.Config) {
		cfg.ProducerAuthConfig = json.RawMessage(`{"token":"dev-token","subject":"operator","scopes":["codeq:operator"],"raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`)
		persistence := map[string]any{}
		if err := json.Unmarshal(cfg.PersistenceConfig, &persistence); err != nil {
			panic(err)
		}
		persistence[fwdNumShards] = shards
		cfg.PersistenceConfig, _ = json.Marshal(persistence)
	}
}

// startOperated starts every node of the cluster and waits until one of them
// leads every shard.
func (c *versionCluster) startOperated(shards int) (leader *versionNode) {
	c.t.Helper()
	for _, i := range []int{1, 2, 0} { // the first one bootstraps, and finds its peers listening
		c.start(c.nodes[i], current, operated(shards))
	}
	c.waitVersion(clusterversion.Build().Max)
	return c.waitOneLeader(operated(shards))
}

// waitOneLeader waits until one node leads every shard. Each shard elects its
// leader by itself, so a node that leads only some of them restarts and loses
// those.
func (c *versionCluster) waitOneLeader(change func(*config.Config)) (leader *versionNode) {
	c.t.Helper()
	wait.Until(c.t, time.Minute, "one node to lead every shard", func() bool {
		var some *versionNode
		for _, n := range c.nodes {
			leads := 0
			for _, group := range n.app.RaftGroups {
				if group.IsLeader() {
					leads++
				}
			}
			if leads == len(n.app.RaftGroups) {
				leader = n
				return true
			}
			if leads > 0 {
				some = n
			}
		}
		if some != nil {
			c.restart(some, current, change)
		}
		return false
	})
	return leader
}

// producers create tasks until they are stopped, and remember when each was
// acknowledged.
type producers struct {
	mu    sync.Mutex
	acked map[string]time.Time
	stop  func()
}

// startProducers creates tasks through each of the nodes at once.
func startProducers(t *testing.T, nodes ...*versionNode) *producers {
	t.Helper()
	l := &producers{acked: map[string]time.Time{}}
	ctx, cancel := context.WithCancel(context.Background())
	var producers sync.WaitGroup
	for _, n := range nodes {
		producers.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				var created domain.Task
				status, _ := doJSON(t, context.Background(), http.MethodPost, n.server.URL+pathTasks, fwdToken,
					map[string]any{keyCommand: fwdCommand, keyPayload: map[string]any{"from": n.id, "n": i}}, &created)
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
func askForBackup(t *testing.T, n *versionNode) backupAnswer {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, n.server.URL+pathBackup, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fwdToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return backupAnswer{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), requestID: resp.Header.Get("X-Request-Id"), body: resp.Body}
}

// refusedBackup asks for a backup that n refuses, and returns the answer.
func refusedBackup(t *testing.T, n *versionNode, want *domain.Error) map[string]any {
	t.Helper()
	resp := askForBackup(t, n)
	raw, err := io.ReadAll(resp.body)
	if err != nil {
		t.Fatal(err)
	}
	body := map[string]any{}
	_ = json.Unmarshal(raw, &body)
	expectDocumentedError(t, resp.status, body, string(raw), "a backup")
	if body["error"] != want.Code {
		t.Fatalf("a backup: %d %.500s, want %s", resp.status, raw, want.Code)
	}
	return body
}

// content is what an archive holds: its manifest and the keys of each shard.
type content struct {
	archive.Manifest
	keys []map[string]bool
}

func readArchive(t *testing.T, r io.Reader) content {
	t.Helper()
	var c content
	m, err := archive.Read(t.Context(), r, func(_ int, entries statestream.Entries) error {
		keys := map[string]bool{}
		c.keys = append(c.keys, keys)
		for {
			key, _, err := entries.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			keys[string(key)] = true
		}
	})
	if err != nil {
		t.Fatalf("read the archive: %v", err)
	}
	c.Manifest = m
	return c
}

func (c content) hasTask(id string) bool {
	for _, keys := range c.keys {
		if keys[statestream.Prefix+"tasks/"+id] {
			return true
		}
	}
	return false
}

// A backup of a cluster that takes writes has a manifest and a stream per shard,
// and every task that was acknowledged before the capture, whichever node is
// asked for it.
func TestBackupOfALiveCluster(t *testing.T) {
	const shards = 2
	c := newVersionCluster(t)
	c.startOperated(shards)
	id := c.waitVersion(clusterversion.Build().Max)
	l := startProducers(t, c.nodes...)
	for _, n := range c.nodes {
		start := time.Now()
		wait.Until(t, wait.DefaultTimeout, "some tasks since the last backup", func() bool {
			return len(l.before(time.Now()))-len(l.before(start)) >= 50
		})
		c.waitOneLeader(operated(shards))
		resp := askForBackup(t, n)
		if resp.status != http.StatusOK || resp.contentType != "application/x-tar" {
			body, _ := io.ReadAll(resp.body)
			t.Fatalf("a backup through %s: %d %.500s", n.id, resp.status, body)
		}
		got := readArchive(t, resp.body)
		if got.ClusterID != id || got.ClusterVersion != clusterversion.Build().Max || got.DataFormatVersion != datadir.FormatVersion ||
			got.NumShards != shards || len(got.keys) != shards || got.CreatedBy.Version == "" {
			t.Fatalf("manifest %+v with %d streams", got.Manifest, len(got.keys))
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
		t.Logf("through %s: %d tasks acknowledged before the capture, %d bytes", n.id, len(acknowledged), got.Bytes())
	}
}

func TestBackupOfANodeWithoutRaft(t *testing.T) {
	c := newVersionCluster(t)
	n := c.nodes[0]
	c.start(n, current, func(cfg *config.Config) {
		operated(3)(cfg)
		cfg.Raft = config.RaftConfig{}
	})
	l := startProducers(t, n)
	wait.Until(t, wait.DefaultTimeout, "some tasks", func() bool { return len(l.before(time.Now())) >= 50 })
	got := readArchive(t, askForBackup(t, n).body)
	if got.NumShards != 3 || got.ClusterID != n.app.ClusterReport().ClusterID || got.Shards[0].AppliedIndex != 0 {
		t.Fatalf("manifest %+v", got.Manifest)
	}
	for _, task := range l.before(got.CapturedAt()) {
		if !got.hasTask(task) {
			t.Errorf("task %s was acknowledged before the capture and is not in the archive", task)
		}
	}
}

// fill puts size bytes into the first shard, more than the sockets between a
// node and a client take. Nothing but a backup reads them.
func fill(t *testing.T, leader *versionNode, size int) {
	t.Helper()
	group, ok := leader.app.RaftGroups[0].(*raftpkg.DB)
	if !ok {
		t.Fatalf("a group is a %T", leader.app.RaftGroups[0])
	}
	value := make([]byte, 1<<20)
	for i := range size / len(value) {
		b := group.Batch()
		err := errors.Join(b.Set(fmt.Appendf(nil, "codeq/results/filler-%04d", i), value, nil), group.Replicate(b.Repr()), b.Close())
		if err != nil {
			t.Fatal(err)
		}
	}
}

// backupRecords returns what the audit trail of a node says about backups, the newest
// record first.
func backupRecords(t *testing.T, n *versionNode) []audit.Record {
	t.Helper()
	var page audit.Page
	path := pathAudit + "?allTenants=true&action=" + string(audit.ClusterBackup)
	if status, body := doJSON(t, context.Background(), http.MethodGet, n.server.URL+path, fwdToken, nil, &page); status != http.StatusOK {
		t.Fatalf("read the audit trail of %s: %d %s", n.id, status, body)
	}
	return page.Records
}

// Nobody can take back a backup that has left the cluster. So its record is written
// before the first byte is sent, and says in the end whether all of it was, or how
// much. It is one record, on every node, also for a request that a follower passed on
// and for a client that left in the middle.
func TestABackupIsOnRecordBeforeItIsSent(t *testing.T) {
	c := newVersionCluster(t)
	leader := c.startOperated(2)
	fill(t, leader, 40<<20)
	var follower *versionNode
	for _, n := range c.nodes {
		if n != leader {
			follower = n
		}
	}
	expect := func(records []audit.Record, i int, answer backupAnswer, outcome audit.Outcome, code string) audit.Record {
		t.Helper()
		if len(records) <= i {
			t.Fatalf("the trail has %+v, want another record", records)
		}
		r := records[i]
		if r.Outcome != outcome || r.Code != code || r.RequestID != answer.requestID || r.RequestID == "" ||
			r.Actor != "operator" || r.TenantID != "dev-tenant" || r.Target != "" {
			t.Fatalf("record %+v, want %s %q for the request %s", r, outcome, code, answer.requestID)
		}
		return r
	}

	left := askForBackup(t, follower)
	if _, err := io.ReadFull(left.body, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	begun := expect(backupRecords(t, leader), 0, left, audit.Unknown, "")
	second := askForBackup(t, leader)
	expect(backupRecords(t, leader), 0, second, audit.Refused, domain.ErrBackupInProgress.Code)
	_ = left.body.Close()
	var records []audit.Record
	wait.Until(t, wait.DefaultTimeout, "the record of the backup whose client left to have an end", func() bool {
		records = backupRecords(t, leader)
		return len(records) == 2 && records[1].Outcome != audit.Unknown
	})
	ended := expect(records, 1, left, audit.Partial, "")
	if sent, _ := ended.Detail[audit.DetailBytes].(float64); sent < 1 || sent >= 40<<20 || ended.ID != begun.ID || !ended.At.Equal(begun.At) {
		t.Fatalf("the backup began as %+v and ended as %+v", begun, ended)
	}

	whole := askForBackup(t, follower)
	counted := &countingReader{r: whole.body}
	got := readArchive(t, counted)
	wait.Until(t, wait.DefaultTimeout, "every node to have the record of the whole backup", func() bool {
		for _, n := range c.nodes {
			if records = backupRecords(t, n); len(records) != 3 || records[0].Outcome == audit.Unknown {
				return false
			}
		}
		return true
	})
	last := expect(records, 0, whole, audit.Succeeded, "")
	if sent, _ := last.Detail[audit.DetailBytes].(float64); int64(sent) != counted.n {
		t.Fatalf("the trail counts %v bytes, and the client got %d", last.Detail[audit.DetailBytes], counted.n)
	}
	// The backup has the records of those before it, and none of itself.
	if !got.hasRecord(ended) || got.hasRecord(last) {
		t.Fatalf("the backup has the record of the one before: %t, of itself: %t", got.hasRecord(ended), got.hasRecord(last))
	}
}

func (c content) hasRecord(r audit.Record) bool {
	for _, keys := range c.keys {
		for key := range keys {
			if strings.HasPrefix(key, statestream.Prefix+"admin/audit/") && strings.HasSuffix(key, "/"+r.ID) {
				return true
			}
		}
	}
	return false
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
	c := newVersionCluster(t)
	leader := c.startOperated(1)
	fill(t, leader, 40<<20)
	var follower *versionNode
	for _, n := range c.nodes {
		if n != leader {
			follower = n
		}
	}
	for name, asked := range map[string]*versionNode{"from the leader": leader, "through a follower": follower} {
		t.Run(name, func(t *testing.T) {
			resp := askForBackup(t, asked)
			if _, err := io.ReadFull(resp.body, make([]byte, 1<<20)); resp.status != http.StatusOK || err != nil {
				t.Fatalf("the backup begins with %d and %v", resp.status, err)
			}
			refusedBackup(t, leader, domain.ErrBackupInProgress)
			refusedBackup(t, follower, domain.ErrBackupInProgress)
			for i := range 50 {
				if status, body := doJSON(t, context.Background(), http.MethodPost, asked.server.URL+pathTasks, fwdToken,
					map[string]any{keyCommand: fwdCommand, keyPayload: i}, nil); status != http.StatusAccepted {
					t.Fatalf("a create during the backup: %d %s", status, body)
				}
			}
			_ = resp.body.Close()
			wait.Until(t, wait.DefaultTimeout, "the next backup to begin", func() bool {
				next := askForBackup(t, asked)
				defer func() { _ = next.body.Close() }()
				return next.status == http.StatusOK
			})
			// The one that began is let go as well.
			wait.Until(t, wait.DefaultTimeout, "a whole backup", func() bool {
				next := askForBackup(t, asked)
				if next.status != http.StatusOK {
					return false
				}
				_, err := archive.Verify(t.Context(), next.body)
				if err != nil {
					t.Fatalf("the backup after it: %v", err)
				}
				return true
			})
		})
	}
}

func TestABackupNeedsOneLeader(t *testing.T) {
	c := newVersionCluster(t)
	c.startOperated(2)
	// The shards elect their leaders one by one. Whoever is alone with one of
	// them answers with the leaders.
	split := func() bool {
		leaders := map[string]bool{}
		for _, group := range c.nodes[0].app.RaftGroups {
			id, _ := group.LeaderInfo()
			leaders[id] = true
		}
		return len(leaders) == 2 && !leaders[""]
	}
	for range 20 {
		if split() {
			break
		}
		for _, n := range c.nodes {
			if n.app.RaftGroups[0].IsLeader() {
				c.restart(n, current, operated(2))
				break
			}
		}
		wait.Until(t, wait.DefaultTimeout, "a leader for each shard", func() bool {
			for _, n := range c.nodes {
				for _, group := range n.app.RaftGroups {
					if id, _ := group.LeaderInfo(); id == "" {
						return false
					}
				}
			}
			return true
		})
	}
	if !split() {
		t.Skip("the shards kept electing one node; TestABackupNeedsTheLeaderOfEveryShard has the rule itself")
	}
	var leaders []string
	for _, n := range c.nodes {
		body := refusedBackup(t, n, domain.ErrLeadershipSplit)
		leaders = append(leaders, fmt.Sprint(body["leaders"]))
	}
	if want := leaders[0]; leaders[1] != want || leaders[2] != want || !strings.Contains(want, "nodeId") {
		t.Fatalf("the nodes name the leaders %q", leaders)
	}
}
