package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const loadCommand = "MEMBERSHIP_LOAD"

// workload creates tasks and finishes them through a few nodes in turn, as clients do
// that try the next node when one does not answer. It remembers what the cluster
// has acknowledged.
type workload struct {
	client *http.Client
	urls   []string
	stop   context.CancelFunc
	ended  sync.WaitGroup

	mu sync.Mutex
	// created has every task with an acknowledged create, and whether an
	// acknowledged result has ended it.
	created map[string]bool
	// lastAck is when the last create was acknowledged, and longest the
	// longest time between two of them.
	lastAck time.Time
	longest time.Duration
	// twice has the creates that failed again when they were repeated once.
	twice []string
}

// startWorkload starts two producers and two workers, and waits until tasks go
// through.
func startWorkload(t *testing.T, through ...*versionNode) *workload {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	l := &workload{
		client:  &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 8}},
		stop:    cancel,
		created: map[string]bool{},
		lastAck: time.Now(),
	}
	for _, n := range through {
		l.urls = append(l.urls, n.server.URL)
	}
	for i := range 2 {
		l.ended.Go(func() { l.produce(ctx, i) })
		l.ended.Go(func() { l.work(ctx, i) })
	}
	t.Cleanup(l.end)
	l.goesOn(t)
	return l
}

func (l *workload) end() {
	l.stop()
	l.ended.Wait()
	l.client.CloseIdleConnections()
}

// post sends one request and returns the status, or zero when there was no answer.
func (l *workload) post(ctx context.Context, url string, body any, out any) int {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+fwdToken)
	resp, err := l.client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0
	}
	if out != nil {
		_ = json.Unmarshal(answer, out)
	}
	return resp.StatusCode
}

// insist sends a request to one node after the other until one of them gives an
// answer that counts, and returns how many have not.
func (l *workload) insist(ctx context.Context, first int, path string, body any, counts func(status int) bool) (failed int) {
	for ; ctx.Err() == nil; failed++ {
		if counts(l.post(ctx, l.urls[(first+failed)%len(l.urls)]+path, body, nil)) {
			break
		}
		pause(ctx)
	}
	return failed
}

// pause is the rhythm of the load. It keeps a client from asking a node that is
// down in a tight loop.
func pause(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Millisecond):
	}
}

func (l *workload) produce(ctx context.Context, producer int) {
	for i := 0; ctx.Err() == nil; i++ {
		id := fmt.Sprintf("load-%d-%d", producer, i)
		failed := l.insist(ctx, i, pathTasks, map[string]any{keyCommand: loadCommand, keyPayload: i, fwdTaskID: id}, func(status int) bool {
			if status != http.StatusAccepted {
				return false
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			l.created[id] = l.created[id] || false
			l.longest = max(l.longest, time.Since(l.lastAck))
			l.lastAck = time.Now()
			return true
		})
		if failed > 1 {
			l.mu.Lock()
			l.twice = append(l.twice, id)
			l.mu.Unlock()
		}
		pause(ctx)
	}
}

func (l *workload) work(ctx context.Context, worker int) {
	for i := worker; ctx.Err() == nil; i++ {
		var task struct {
			ID string `json:"id"`
		}
		if l.post(ctx, l.urls[i%len(l.urls)]+pathClaim, map[string]any{keyCommands: []string{loadCommand}, fwdLease: 60}, &task) != http.StatusOK {
			pause(ctx)
			continue
		}
		l.insist(ctx, i, pathTasks+"/"+task.ID+"/result", map[string]any{keyStatus: statusCompleted, keyResult: okResult}, func(status int) bool {
			if status == http.StatusOK {
				l.mu.Lock()
				defer l.mu.Unlock()
				l.created[task.ID] = true
			}
			// A conflict says that an attempt without an answer has ended it.
			return status == http.StatusOK || status == http.StatusConflict
		})
	}
}

// acknowledged returns how many tasks were created, and how many of them have
// ended.
func (l *workload) acknowledged() (created, ended int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, done := range l.created {
		created++
		if done {
			ended++
		}
	}
	return created, ended
}

// goesOn waits until more tasks were created and more have ended.
func (l *workload) goesOn(t *testing.T) {
	t.Helper()
	created, ended := l.acknowledged()
	wait.Until(t, 60*time.Second, "the load to go on", func() bool {
		nowCreated, nowEnded := l.acknowledged()
		return nowCreated >= created+10 && nowEnded >= ended+10
	})
}

// measure starts to look for the longest time without an acknowledged create, and
// gap returns it.
func (l *workload) measure() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.longest, l.lastAck = 0, time.Now()
}

// failedTwice returns the creates that were not acknowledged when they were repeated
// once, on another node.
func (l *workload) failedTwice() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.twice)
}

func (l *workload) gap() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return max(l.longest, time.Since(l.lastAck))
}

// expectKept ends the load and fails unless a node has every task that was
// acknowledged, and every result.
func (l *workload) expectKept(t *testing.T, on *versionNode) {
	t.Helper()
	l.end()
	for id, ended := range l.created {
		var task struct {
			Status domain.TaskStatus `json:"status"`
		}
		var status int
		var answer string
		if !wait.Poll(20*time.Second, func() bool {
			status, answer = doJSON(t, context.Background(), http.MethodGet, on.server.URL+pathTasks+"/"+id, fwdToken, nil, &task)
			return status == http.StatusOK && (!ended || task.Status == domain.StatusCompleted)
		}) {
			t.Fatalf("task %s was acknowledged (ended: %t), and %s has %d %s", id, ended, on.id, status, answer)
		}
	}
	created, ended := l.acknowledged()
	t.Logf("%s has all %d tasks, %d of them with a result", on.id, created, ended)
}

// leaderOf returns the running node that leads a group.
func (c *memberCluster) leaderOf(group int, among ...*versionNode) *versionNode {
	c.t.Helper()
	var leader *versionNode
	wait.Until(c.t, 30*time.Second, fmt.Sprintf("a leader of group %d", group), func() bool {
		for _, n := range among {
			if n.app != nil && n.groups()[group].IsLeader() {
				leader = n
				return true
			}
		}
		return false
	})
	return leader
}

// giveLead makes a node the leader of one group.
func (c *memberCluster) giveLead(group int, to *versionNode, among ...*versionNode) {
	c.t.Helper()
	wait.Until(c.t, 30*time.Second, fmt.Sprintf("%s to lead group %d", to.id, group), func() bool {
		if to.groups()[group].IsLeader() {
			return true
		}
		ctx, cancel := context.WithTimeout(c.t.Context(), 5*time.Second)
		defer cancel()
		_ = c.leaderOf(group, among...).groups()[group].TransferLeadership(ctx, to.id)
		return false
	})
}

// trail returns the audit records that a node has, the oldest first, once the
// newest is one of an action on a target with a given outcome.
func (c *memberCluster) trail(on *versionNode, action audit.Action, target string, outcome audit.Outcome) []audit.Record {
	c.t.Helper()
	var page audit.Page
	wait.Until(c.t, 20*time.Second, fmt.Sprintf("the record of %s %s on %s", action, target, on.id), func() bool {
		page = audit.Page{}
		status, _ := c.operate(on, http.MethodGet, pathAudit+"?limit=500", nil, &page)
		if status != http.StatusOK || len(page.Records) == 0 {
			return false
		}
		newest := page.Records[0]
		return newest.Action == action && newest.Target == target && newest.Outcome == outcome
	})
	expectDocumentedFacts(c.t, page.Records)
	for _, r := range page.Records {
		if r.Actor != "ops" || r.TenantID != "dev-tenant" || r.RequestID == "" {
			c.t.Errorf("a record does not say who has sent which request: %+v", r)
		}
	}
	slices.Reverse(page.Records)
	return page.Records
}

// did is what a record says about its action.
func did(r audit.Record) string {
	return strings.TrimSpace(fmt.Sprintf("%s %s %v %s", r.Target, r.Outcome, r.Detail, r.Code))
}

// A fourth node joins under load. The logs of the others do not reach back to the
// beginning, so it needs a snapshot of every group. Then it leads, and the nodes
// that know it from its record only forward to it. In the end it removes itself.
func TestANodeJoinsUnderLoadLeadsAndLeaves(t *testing.T) {
	parallelCluster(t)
	for name, layout := range map[string]struct{ mux, certificates bool }{
		"one listener":                             {mux: true},
		"a port for each group":                    {},
		"a port for each group, with certificates": {certificates: true},
	} {
		t.Run(name, func(t *testing.T) {
			certs := newClusterCerts(t)
			c := newMemberCluster(t, 2, func(cfg *config.Config) {
				cfg.Raft.MuxEnabled, cfg.Raft.TrailingLogs = layout.mux, 1
				if layout.certificates {
					certs.mode(&versionNode{id: cfg.Raft.SelfID}, config.RaftTLSStrict, false)(cfg)
				}
			})
			one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
			l := startWorkload(t, one, two, three)
			for _, n := range c.nodes {
				for i, g := range n.groups() {
					if err := g.Snapshot(); err != nil {
						t.Fatalf("snapshot of group %d on %s: %v", i, n.id, err)
					}
				}
			}

			four := c.newcomer("node-4", nil)
			if outcome := c.add(two, four); outcome.ID != four.id {
				t.Fatalf("the add is %+v", outcome)
			}
			for i, g := range four.groups() {
				if got, err := g.SnapshotDiskUsage(); err != nil || got.LatestBytes == 0 {
					t.Errorf("node-4 has %+v, %v in group %d; it got no snapshot", got, err, i)
				}
			}
			l.goesOn(t)
			c.expectMembers(three, one, two, three, four)
			waitReadiness(t, four.server.URL, "/readyz", http.StatusOK, bodyReadyRaft)
			if again := c.add(three, four); again.Changed {
				t.Errorf("the repeated add is %+v", again)
			}

			// An election can take a lead away again on a busy machine. One can also have made
			// node-4 the leader already. Then a transfer has nothing to do and leaves no
			// record, so another node gets a lead for the next one.
			moved := false
			wait.Until(t, 60*time.Second, "a transfer to make node-4 the leader of every group", func() bool {
				moved = c.change(one, http.MethodPost, pathTransfer, map[string]string{"to": four.id}).Changed || moved
				if !moved {
					c.giveLead(0, two, one, two, three, four)
				}
				return moved && !slices.ContainsFunc(four.groups(), func(g *raftpkg.DB) bool { return !g.IsLeader() })
			})
			l.goesOn(t)

			if outcome := c.remove(four, four.id); outcome.ID != four.id {
				t.Fatalf("the removal is %+v", outcome)
			}
			wait.Until(t, wait.DefaultTimeout, "node-4 to learn that it was removed", func() bool { return four.app.CheckServing() != nil })
			expectRefusals(t, four, "it was removed")
			l.goesOn(t)
			c.expectMembers(one, one, two, three)
			if again := c.remove(two, four.id); again.Changed {
				t.Errorf("the repeated removal is %+v", again)
			}
			l.expectKept(t, c.leaderOf(0, c.nodes...))

			// Each change has left one record, on whichever node it has ended. Only a
			// transfer was asked for as often as an election got in its way. The removal
			// was asked for again when a voter was too slow for it. Such an attempt has a
			// record of its own, as refused, or as partial once it has changed a group.
			trail := slices.DeleteFunc(c.trail(two, audit.ClusterMemberRemove, four.id, audit.Succeeded), func(r audit.Record) bool {
				return r.Action == audit.ClusterMemberRemove && r.Target == four.id && r.Outcome != audit.Succeeded
			})
			added, transferred, removed := trail[0], trail[1:len(trail)-1], trail[len(trail)-1]
			if want := "node-4 succeeded map[groups:2 raftAddr:" + memberOf(four).RaftAddr + "]"; added.Action != audit.ClusterMemberAdd || did(added) != want {
				t.Errorf("the trail begins with %+v, want %s", added, want)
			}
			if want := "node-4 succeeded map[force:false groups:2]"; did(removed) != want {
				t.Errorf("the trail ends with %+v, want %s", removed, want)
			}
			if !slices.ContainsFunc(transferred, func(r audit.Record) bool { return r.Outcome == audit.Succeeded }) ||
				slices.ContainsFunc(transferred, func(r audit.Record) bool { return r.Action != audit.ClusterTransfer || r.Target != four.id }) {
				t.Errorf("between the two the trail has %+v, want the transfer to node-4", transferred)
			}
		})
	}
}

// A node dies for good. It is removed while it is dead, and a new one with
// another ID takes its place. No task is lost on the way, whichever node died.
func TestADeadNodeIsReplacedUnderLoad(t *testing.T) {
	parallelCluster(t)
	c := newMemberCluster(t, 2, nil)
	l := startWorkload(t, c.nodes...)
	dead := c.leaderOf(0, c.nodes...)
	dead.stop()
	var alive []*versionNode
	for _, n := range c.nodes {
		if n != dead {
			alive = append(alive, n)
		}
	}
	l.goesOn(t)

	c.remove(alive[0], dead.id)
	c.expectMembers(alive[1], alive...)
	four := c.newcomer("node-4", func(cfg *config.Config) { cfg.Raft.Join = []string{alive[0].server.URL, alive[1].server.URL} })
	c.add(alive[1], four)
	l.goesOn(t)
	c.expectMembers(four, alive[0], alive[1], four)
	for _, g := range four.groups() {
		if standing := g.Standing(); standing != membership.Voter {
			t.Errorf("node-4 is %s", standing)
		}
	}
	l.expectKept(t, four)
}

// A removal that would leave too few voters is refused, and force gets as far as
// the voters that stay can still confirm it.
func TestARemovalLeavesAQuorum(t *testing.T) {
	parallelCluster(t)
	c := newMemberCluster(t, 2, nil)
	one, two, three := c.nodes[0], c.nodes[1], c.nodes[2]
	refused := func(through *versionNode, id, query, reason string) {
		t.Helper()
		var status int
		var answer string
		wait.Until(t, 60*time.Second, "an answer that is final", func() bool {
			status, answer = c.operate(through, http.MethodDelete, pathMembers+"/"+id+query, nil, nil)
			return status != http.StatusServiceUnavailable
		})
		if status != http.StatusConflict || !strings.Contains(answer, `"error":"quorum_at_risk"`) || !strings.Contains(answer, reason) {
			t.Fatalf("DELETE %s%s = %d %s, want 409 with %q", id, query, status, answer, reason)
		}
	}
	three.stop()
	for _, query := range []string{"", "?force=true"} {
		refused(one, two.id, query, "node-3 does not answer the leader")
	}
	c.start(three, current, c.configured(three, nil))
	c.expectMembers(three, one, two, three)

	c.remove(one, three.id)
	c.expectMembers(two, one, two)
	refused(one, two.id, "", "force=true removes it all the same")
	c.change(two, http.MethodDelete, pathMembers+"/"+two.id+"?force=true", nil)
	c.expectMembers(one, one)
	refused(one, one.id, "?force=true", "node-1 is the only voter")
	c.waitWrites()
	trail := c.trail(one, audit.ClusterMemberRemove, one.id, audit.Refused)
	if last := trail[len(trail)-1]; did(last) != "node-1 refused map[force:true] quorum_at_risk" {
		t.Errorf("the refusal has left %+v", last)
	}
}

// A transfer hands over what an election would have to decide after a timeout.
func TestATransferStopsTheWritesForAMoment(t *testing.T) {
	parallelCluster(t)
	const election = 5 * time.Second
	c := newMemberCluster(t, 2, func(cfg *config.Config) {
		ms := int(election / time.Millisecond)
		cfg.Raft.HeartbeatMS, cfg.Raft.ElectionMS, cfg.Raft.LeaderLeaseMS = ms, ms, ms/2
	})
	l := startWorkload(t, c.nodes...)
	l.measure()
	for _, n := range c.nodes {
		if outcome := c.change(c.nodes[0], http.MethodPost, pathTransfer, map[string]string{"to": n.id}); outcome.ID != n.id {
			t.Fatalf("the transfer to %s is %+v", n.id, outcome)
		}
		for i, g := range n.groups() {
			if !g.IsLeader() {
				t.Fatalf("%s does not lead group %d after the transfer", n.id, i)
			}
		}
		l.goesOn(t)
	}
	// Without a name the leader picks the other node that suits best.
	last := c.nodes[len(c.nodes)-1]
	if outcome := c.change(last, http.MethodPost, pathTransfer, nil); !outcome.Changed || outcome.ID == last.id {
		t.Fatalf("a transfer away from %s is %+v", last.id, outcome)
	}
	l.goesOn(t)
	gap := l.gap()
	t.Logf("the longest time without an acknowledged create over four transfers is %v", gap)
	if gap >= election {
		t.Errorf("no create was acknowledged for %v; a transfer needs no election timeout of %v", gap, election)
	}
	l.expectKept(t, last)
}

// lateStep holds up the first request for one kind of step in the second group.
// It lets the request through when the one who sent it is gone, as a network does
// that delivers late.
type lateStep struct {
	action  membership.Action
	arrived chan struct{}
	release chan struct{}
	answer  chan int
	once    sync.Once
}

// holdStep puts a lateStep between the network and the application of a node.
func holdStep(n *versionNode, action membership.Action) *lateStep {
	s := &lateStep{action: action, arrived: make(chan struct{}), release: make(chan struct{}), answer: make(chan int, 1)}
	n.handler.Store(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, n.app.Engine) }))
	return s
}

func (s *lateStep) serve(w http.ResponseWriter, r *http.Request, app http.Handler) {
	var late bool
	if strings.HasSuffix(r.URL.Path, "/cluster/node/groups/1") {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var step membership.Step
		if err := json.Unmarshal(body, &step); err == nil && step.Action == s.action {
			s.once.Do(func() { late = true; close(s.arrived) })
		}
	}
	if !late {
		app.ServeHTTP(w, r)
		return
	}
	<-s.release
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, r.WithContext(context.WithoutCancel(r.Context())))
	s.answer <- rec.Code
}

// The node that changes the members dies between two groups, right before the
// second one has the change. What it leaves behind serves. Whoever leads next can
// finish the change or take it back, and the step that the dead node has sent
// does nothing when it arrives after that.
func TestTheLeaderDiesInTheMiddleOfAChange(t *testing.T) {
	parallelCluster(t)
	const add, remove = http.MethodPost, http.MethodDelete
	for name, tc := range map[string]struct {
		step        membership.Action // that does not get to the second group in time
		first, then string            // the change it belongs to, and the one after it
	}{
		"an add is repeated":      {membership.Promote, add, add},
		"an add is taken back":    {membership.Promote, add, remove},
		"a removal is repeated":   {membership.Demote, remove, remove},
		"a removal is taken back": {membership.Demote, remove, add},
	} {
		t.Run(name, func(t *testing.T) {
			c := newMemberCluster(t, 2, nil)
			decides, leads, asked := c.nodes[0], c.nodes[1], c.nodes[2]
			four := c.newcomer("node-4", nil)
			if tc.first == remove {
				c.add(asked, four)
			}
			request := func(change string) (path string, body any) {
				if change == add {
					return pathMembers, memberOf(four)
				}
				return pathMembers + "/" + four.id, nil
			}
			l := startWorkload(t, c.nodes...)
			late := holdStep(leads, tc.step)
			path, body := request(tc.first)
			ended := c.stopBefore(late, func() {
				c.giveLead(0, decides, c.nodes...)
				c.giveLead(1, leads, c.nodes...)
			}, func() (int, string) {
				return rawJSON(l.client, tc.first, asked.server.URL+path, body)
			}, func() {
				if tc.first == add {
					c.remove(asked, four.id)
				} else {
					c.add(asked, four)
				}
			})
			decides.server.CloseClientConnections()
			decides.stop()
			if last := <-ended; last.status < http.StatusInternalServerError {
				t.Fatalf("the change has ended with %d %s", last.status, last.answer)
			}

			// It votes in one group of two, and that is enough to serve.
			waitReadiness(t, four.server.URL, "/readyz", http.StatusOK, bodyReadyRaft)
			c.start(decides, current, c.configured(decides, nil))
			path, body = request(tc.then)
			c.change(asked, tc.then, path, body)
			close(late.release)
			if status := <-late.answer; status != http.StatusServiceUnavailable {
				t.Errorf("the step of the dead node is answered with %d", status)
			}
			want := []*versionNode{decides, leads, asked}
			if tc.then == add {
				want = append(want, four)
			}
			c.expectMembers(asked, want...)
			l.goesOn(t)
			l.expectKept(t, c.leaderOf(0, want...))
		})
	}
}

// changeEnd is how a request for a change was answered.
type changeEnd struct {
	status int
	answer string
}

// stopBefore asks for a change until it gets to a late step. arrange brings the
// leads to where they have to be, and is repeated when an election has moved one.
// A change that was refused because a voter was too slow is asked for again too. If
// the election came after arrange, another node got the step, and the change is made:
// takeBack undoes it before the next try.
func (c *memberCluster) stopBefore(late *lateStep, arrange func(), ask func() (status int, answer string), takeBack func()) (ended chan changeEnd) {
	c.t.Helper()
	ended = make(chan changeEnd, 1)
	for deadline := time.Now().Add(2 * time.Minute); ; {
		arrange()
		go func() {
			status, answer := ask()
			ended <- changeEnd{status, answer}
		}()
		select {
		case <-late.arrived:
			return ended
		case last := <-ended:
			made := last.status == http.StatusOK
			again := made || last.status == http.StatusServiceUnavailable || tooSlow(last.status, last.answer)
			if !again || time.Now().After(deadline) {
				c.t.Fatalf("the change has ended with %d %s before the second group", last.status, last.answer)
			}
			if made {
				takeBack()
			}
		case <-time.After(60 * time.Second):
			c.t.Fatal("the change does not get to the second group")
		}
	}
}

// rawJSON is doJSON for a goroutine that is not the one of the test.
func rawJSON(client *http.Client, method, url string, body any) (int, string) {
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(method, url, bytes.NewReader(raw))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+fwdToken)
	resp, err := client.Do(req)
	if err != nil {
		return http.StatusBadGateway, err.Error()
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

// A new member can have the whole log and still be busy writing it to its store,
// which is what it answers from. Until the store holds what the cluster had when
// the node was added, the node has no vote and serves nobody.
func TestANewMemberServesOnceItsStoreIsThere(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	const id = "node-4"
	var store hold.Gate
	raftBeforeApply = func(node string, _ uint64) {
		if node == id {
			store.Wait()
		}
	}
	t.Cleanup(func() { raftBeforeApply = nil })
	c := newMemberCluster(t, 2, nil)
	task := c.createTask()

	store.Close()
	defer store.Open()
	n := c.newcomer(id, nil)
	var status int
	var answer string
	wait.Until(t, 60*time.Second, "an add that waits for the store of node-4", func() bool {
		status, answer = c.operate(c.nodes[0], http.MethodPost, pathMembers+"?timeoutSeconds=2", memberOf(n), nil)
		// The leader also says so before the node has got anything of the log.
		at := n.groups()[0].Progress()
		return status != http.StatusServiceUnavailable || strings.Contains(answer, "its store has entry") && at.LastIndex > at.AppliedIndex
	})
	if status != http.StatusServiceUnavailable || !strings.Contains(answer, `"error":"member_not_ready"`) {
		t.Fatalf("an add with a store that is behind = %d %s", status, answer)
	}
	for i, g := range n.groups() {
		if at := g.Progress(); g.Standing() == membership.Voter || i == 0 && at.AppliedIndex >= at.LastIndex {
			t.Errorf("group %d of a node with a store that is behind: %s at %+v", i, g.Standing(), at)
		}
	}
	waitNoMember(t, n.server.URL, &membership.NotServingError{Standing: membership.NonVoter}, true)

	store.Open()
	c.add(c.nodes[0], n)
	if status, answer := doJSON(t, t.Context(), http.MethodGet, n.server.URL+pathTasks+"/"+task, fwdToken, nil, nil); status != http.StatusOK {
		t.Errorf("the first read of a new member = %d %s, want the task that was there before it", status, answer)
	}
}

// While one member holds the cluster at the version of the last release, nobody
// changes the members, whichever node is asked.
func TestTheMembersStayDuringAnUpgrade(t *testing.T) {
	parallelCluster(t)
	version := clusterversion.ClusterMembers.Since()
	pin, pinned := int(version)-1, true
	c := newMemberClusterAt(t, version-1, 1, func(cfg *config.Config) {
		if pinned && cfg.Raft.SelfID == topicNodeThree {
			cfg.Raft.MaxClusterVersion = &pin
		}
	})
	member := membership.Member{ID: "node-4", RaftAddr: "127.0.0.1:19999", HTTPAddr: "http://127.0.0.1:1"}
	for _, n := range c.nodes {
		for request, body := range map[string]any{
			"GET " + pathMembers: nil, "POST " + pathMembers: member, "DELETE " + pathMembers + "/node-1": nil, "POST " + pathTransfer: nil,
		} {
			method, path, _ := strings.Cut(request, " ")
			status, answer := c.operate(n, method, path, body, nil)
			if status != http.StatusServiceUnavailable || !strings.Contains(answer, `"error":"feature_unavailable"`) || !strings.Contains(answer, "needs cluster version 3 and the cluster is at 2") {
				t.Errorf("%s on %s = %d %s", request, n.id, status, answer)
			}
		}
	}
	pinned = false
	c.restart(c.nodes[2], current, c.configured(c.nodes[2], nil))
	c.waitVersion(clusterversion.Build().Max)
	c.expectMembers(c.nodes[0], c.nodes...)
}

// The nodes get other HTTP addresses, as they do when their port changes or when
// they go over to TLS: one after the other starts again, with settings that name
// the new ones. The cluster has records by then, with the addresses from before. A
// node that was added knows the others by these alone, and by the new ones once
// somebody has added a node, or the same one once more.
func TestTheNodesGetOtherHTTPAddresses(t *testing.T) {
	parallelCluster(t)
	c := newMemberCluster(t, 1, nil)
	one, four := c.nodes[0], c.newcomer("node-4", nil)
	c.add(one, four)

	moved, before := map[string]string{}, one.server.URL
	for _, n := range c.nodes {
		old := n.server
		n.server = httptest.NewServer(n)
		old.CloseClientConnections()
		old.Close()
		moved[n.id] = n.server.URL
	}
	for _, n := range c.nodes {
		c.restart(n, current, c.configured(n, func(cfg *config.Config) { cfg.Raft.PeerHTTPAddrs = moved }))
	}
	c.giveLead(0, one, append(slices.Clone(c.nodes), four)...)
	creates := func(through *versionNode) bool {
		status, _ := doJSON(t, t.Context(), http.MethodPost, through.server.URL+pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, nil)
		return status == http.StatusAccepted
	}
	for _, n := range c.nodes {
		wait.Until(t, 20*time.Second, n.id+" to reach the leader", func() bool { return creates(n) })
	}
	if creates(four) && !four.leads() {
		t.Error("node-4 reaches the leader at an address that nobody has told it")
	}

	member := memberOf(one)
	member.HTTPAddr = before
	if status, answer := c.operate(one, http.MethodPost, pathMembers, member, nil); status != http.StatusConflict ||
		!strings.Contains(answer, "change the setting on every node that has it, or add the machine under a new ID") {
		t.Errorf("an address that the settings contradict: %d %s", status, answer)
	}
	if outcome := c.add(one, four); outcome.Changed {
		t.Errorf("node-4 is a member already: %+v", outcome)
	}
	wait.Until(t, 20*time.Second, "node-4 to reach the leader", func() bool { return creates(four) })
}

// Nodes that do not fit are refused before anything changes.
func TestNodesThatCannotJoin(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c := newMemberCluster(t, 2, nil)
	other := newMemberCluster(t, 2, nil)
	waits := c.newcomer("node-4", nil)
	oneShard := &memberCluster{versionCluster: c.versionCluster, shards: 1}
	small := oneShard.newcomer("node-5", nil)
	earlier := c.newNode("node-6")
	c.start(earlier, buildOnly, c.joining(earlier, c.freeRaftAddr(), func(cfg *config.Config) { cfg.Raft.Join = nil }))

	foreign := other.newcomer("node-8", nil)
	other.add(other.nodes[0], foreign)
	founder := c.newNode("node-9")
	c.start(founder, current, c.joining(founder, c.freeRaftAddr(), func(cfg *config.Config) { cfg.Raft.Join = nil }))

	good := memberOf(waits)
	for name, tc := range map[string]struct {
		member membership.Member
		status int
		answer string
	}{
		"no HTTP address":            {membership.Member{ID: good.ID, RaftAddr: good.RaftAddr}, http.StatusBadRequest, `"field":"httpAddr"`},
		"no address for each group":  {membership.Member{ID: good.ID, RaftAddr: "0.0.0.0:7000", HTTPAddr: good.HTTPAddr}, http.StatusBadRequest, `"field":"raftAddr"`},
		"the address of another":     {membership.Member{ID: good.ID, RaftAddr: good.RaftAddr, HTTPAddr: c.nodes[1].server.URL}, http.StatusConflict, "is the node node-2"},
		"another Raft address":       {membership.Member{ID: good.ID, RaftAddr: "127.0.0.1:19999", HTTPAddr: good.HTTPAddr}, http.StatusConflict, "it announces the Raft address " + good.RaftAddr},
		"a member of another":        {memberOf(foreign), http.StatusConflict, "its data directory belongs to cluster"},
		"the ID of a member":         {memberOf(other.nodes[1]), http.StatusConflict, "says that node-2 is at " + c.nodes[1].server.URL},
		"another number of shards":   {memberOf(small), http.StatusConflict, "it has 1 shard groups and the cluster has 2"},
		"a node of an older release": {memberOf(earlier), http.StatusConflict, "answers without a node ID"},
		"a node that does not wait":  {memberOf(founder), http.StatusConflict, "start it with raft.join and an empty data directory"},
		"nobody":                     {membership.Member{ID: "node-7", RaftAddr: "127.0.0.1:19998", HTTPAddr: "http://127.0.0.1:1"}, http.StatusServiceUnavailable, `"error":"member_not_ready"`},
	} {
		var status int
		var answer string
		wait.Poll(30*time.Second, func() bool {
			status, answer = c.operate(c.nodes[2], http.MethodPost, pathMembers+"?timeoutSeconds=20", tc.member, nil)
			return !strings.Contains(answer, `"error":"leader_unavailable"`)
		})
		if status != tc.status || !strings.Contains(answer, tc.answer) {
			t.Errorf("%s: %d %s, want %d with %q", name, status, answer, tc.status, tc.answer)
		}
	}
	c.expectMembers(c.nodes[0], c.nodes...)
	// The one that does not wait says itself what it needs.
	waitNoMember(t, founder.server.URL, &membership.NotServingError{Standing: membership.NotContacted}, false)
	expectRefusals(t, founder, "one that is to join a cluster starts with raft.join")
}
