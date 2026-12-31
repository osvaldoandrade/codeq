package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/gin-gonic/gin"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	backupapp "github.com/osvaldoandrade/codeq/internal/application/backup"
	callbacksapp "github.com/osvaldoandrade/codeq/internal/application/callbacks"
	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	queuesapp "github.com/osvaldoandrade/codeq/internal/application/queues"
	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Issue #815: a write that fails in replication is no fault of the client. It
// is 503 leader_unavailable when it was never written, and 504 outcome_unknown
// when it may still be committed.

// failingRaft leads until a write reaches it and fails that write with err,
// after which it follows, as a leader that lost its quorum does. Before that it
// takes as many writes into store as takes says.
type failingRaft struct {
	err   error
	lost  bool
	store *pebbledb.DB
	takes int
}

func (r *failingRaft) IsLeader() bool         { return !r.lost }
func (r *failingRaft) LeaderHTTPAddr() string { return "http://new-leader:8080" }
func (r *failingRaft) Replicate(repr []byte) error {
	if r.takes == 0 {
		r.lost = true
		return r.err
	}
	r.takes--
	write := r.store.NewBatch()
	defer write.Close()
	if err := write.SetRepr(bytes.Clone(repr)); err != nil {
		return err
	}
	return r.store.Apply(write, pebbledb.NoSync)
}

type claimsByToken map[string]*auth.Claims

func (m claimsByToken) Validate(token string) (*auth.Claims, error) {
	if claims := m[token]; claims != nil {
		return claims, nil
	}
	return nil, auth.ErrInvalidToken
}

// replicatedApp is the HTTP API over a store whose writes go through a
// failingRaft, and one request per route that writes.
type replicatedApp struct {
	engine *gin.Engine
	store  *pebbledb.DB
	raft   *failingRaft
	writes map[string]writeRequest
	trail  *auditapp.Trail
	// panics counts the requests whose handler panicked. The server recovers such a
	// panic and answers 500, and the handler has not done what the test asks about.
	panics atomic.Int32
}

// notePanics counts a request that ends in a panic, and leaves the panic to the
// recovery of the server.
func (a *replicatedApp) notePanics(c *gin.Context) {
	returned := false
	defer func() {
		if !returned {
			a.panics.Add(1)
		}
	}()
	c.Next()
	returned = true
}

type writeRequest struct {
	path, token string
	body        any
}

// The routes about the members of the cluster.
const (
	addsMember     = "POST /v1/codeq/admin/cluster/members"
	removesMember  = "DELETE /v1/codeq/admin/cluster/members/:id"
	movesLead      = "POST /v1/codeq/admin/cluster/transfer"
	takesStep      = "POST /v1/codeq/admin/cluster/node/groups/:group"
	welcomesMember = "POST /v1/codeq/admin/cluster/node/welcome"
	keepsRecord    = "POST /v1/codeq/admin/cluster/node/transferred"
)

// goesOn reports whether a route changes the members. That takes many writes,
// and the same request goes on where one of them has failed, whatever became of
// that one.
func goesOn(route string) bool {
	return route == addsMember || route == removesMember || route == movesLead
}

// failingGroup is the only group of a cluster of three nodes, for the service
// that changes its members. This node leads it, and a step with its members
// fails like every other write.
type failingGroup struct {
	membersapp.Groups // what a recovery asks for, which none of the routes here does
	store             *pebblestore.MemberStore
	raft              *failingRaft
}

const (
	failingCluster = "failing"
	failingFence   = 7
)

func (failingGroup) Self() string      { return "node-1" }
func (failingGroup) Count() int        { return 1 }
func (failingGroup) Leader(int) string { return "node-1" }

func (failingGroup) History() membership.History { return membership.History{} }

func (failingGroup) View(context.Context) (membership.Node, error) {
	return membership.Node{ID: "node-1", Cluster: failingCluster, Groups: []membership.Group{{Leader: "node-1"}}}, nil
}

func (g failingGroup) Take(_ context.Context, _ int, step membership.Step) (membership.Group, error) {
	if step.Action != membership.Fence {
		return membership.Group{}, g.raft.Replicate(nil)
	}
	group := membership.Group{Leader: "node-1", LastIndex: failingFence, Fence: failingFence}
	for _, id := range []string{"node-1", "node-2", "node-3"} {
		group.Servers = append(group.Servers, membership.Server{ID: id, RaftAddr: id + ":7000", Voter: true, Answers: true, LastLog: failingFence})
	}
	return group, nil
}

func (g failingGroup) Lead(context.Context) (membersapp.Lead, error) { return failingLead{g}, nil }

// failingLead ends with the first write.
type failingLead struct{ failingGroup }

func (l failingLead) Confirm(context.Context) error {
	if l.raft.lost {
		return &membership.LeadLostError{}
	}
	return nil
}
func (l failingLead) Put(ctx context.Context, m membership.Member) error { return l.store.Put(ctx, m) }
func (l failingLead) Delete(ctx context.Context, id string) error        { return l.store.Delete(ctx, id) }

// nodeToAdd is node-4, which waits to be added.
type nodeToAdd struct{ membersapp.Nodes }

func (nodeToAdd) Version(context.Context, string) (clusterid.Report, error) {
	return clusterid.Report{NodeID: "node-4"}, nil
}

func (nodeToAdd) View(context.Context, string) (membership.Node, error) {
	return membership.Node{ID: "node-4", Joining: true, Groups: []membership.Group{{Address: "node-4:7000"}}}, nil
}

// newFailingMembers returns the service that changes the members of that cluster.
func newFailingMembers(db *pebblestore.DB, raft *failingRaft, logger *slog.Logger) *membersapp.Service {
	store := pebblestore.NewMemberStore(db)
	return membersapp.NewService(membersapp.Config{
		Groups: failingGroup{store: store, raft: raft}, Nodes: nodeToAdd{}, Records: store.All,
		Address: func(string) string { return "" }, Configured: func(string) string { return "" },
		AddressIn: func(raftAddr string, _ int) (string, error) { return raftAddr, nil },
		Cluster:   func() clusterid.State { return clusterid.State{ID: failingCluster} },
		Formed:    func() bool { return true },
		Turn:      membersapp.NewTurn(), Logger: logger, Poll: time.Millisecond,
	})
}

func newReplicatedApp(t *testing.T) *replicatedApp {
	t.Helper()
	return newWritingApp(t, nil)
}

// newWritingApp is newReplicatedApp. With a forwarder, the routes get its
// gates and the store keeps writing: the replication does not break.
func newWritingApp(t *testing.T, forwarder *leaderforward.Forwarder) *replicatedApp {
	t.Helper()
	ctx := context.Background()
	const (
		command = "replicated"
		halted  = "halted" // a paused queue
		tenant  = "tenant-a"
		worker  = "worker-1"
	)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
	must(err)
	t.Cleanup(func() { _ = db.Close() })
	tasks, err := pebblestore.OpenTaskRepository(db, time.UTC, "fixed", 1, 5)
	must(err)
	queueStates, err := pebblestore.OpenQueueStateStore(db)
	must(err)
	topics, outbox := pebblestore.NewTopicStore(db), pebblestore.NewOutbox(db)
	discard, broken := slog.New(slog.DiscardHandler), &failingRaft{}
	scheduler := services.NewSchedulerService(tasks, time.UTC, time.Now, 60, 50, 1, "fixed", 1, 900)
	out := &replicatedApp{store: db.Raw(), raft: broken}
	app := &Application{
		Config:        &config.Config{},
		Engine:        (&pebbleRuntime{cfg: &config.Config{}, logger: discard}).httpEngine(),
		Scheduler:     scheduler,
		Results:       services.NewResultsService(pebblestore.NewResultRepository(db, time.UTC), discard, time.Now, time.UTC),
		Queues:        queuesapp.NewService(queueStates, tasks, discard, time.Now),
		Topics:        topicsapp.NewService(topics, time.Now),
		Schedules:     schedulesapp.NewService(pebblestore.NewScheduleStore(db), schedulesapp.ParseCron, time.Now, schedulesapp.WithTasks(scheduler)),
		Audit:         auditapp.NewTrail(pebblestore.NewAuditStore(db), time.Now, discard),
		Members:       newFailingMembers(db, broken, discard),
		Callbacks:     callbacksapp.NewService(pebblestore.Outboxes{outbox}),
		Logger:        discard,
		LeaderForward: forwarder,

		TopicSubscriptions: topicsapp.NewSubscriptions(topics, tasks, discard, time.Now),
		Messages:           topicsapp.NewPublisher(pebblestore.NewPublisher(topics, tasks), nil, limits.Limits{}, time.Now),
		ProducerValidator: claimsByToken{
			"admin":    {Subject: "admin", Scopes: []string{"codeq:admin"}, Raw: map[string]any{"tenantId": tenant}},
			"operator": {Subject: "operator", Scopes: []string{"codeq:operator"}, Raw: map[string]any{"tenantId": tenant}},
		},
		WorkerValidator: claimsByToken{worker: {
			Subject: worker, EventTypes: []string{"*"}, Raw: map[string]any{"tenantId": tenant},
			Scopes: []string{"codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result"},
		}},
	}
	// A backup reads the store, as it does on a server without Raft, and is on record
	// before it is sent. It ends before the store closes. The cluster has its ID, without
	// which there is no backup of it.
	must(pebblestore.NewClusterStore(db, nil).Write(ctx, failingCluster))
	app.downloads, app.endDownloads = context.WithCancel(ctx)
	app.Backups = backupapp.NewService(app.downloads, backupapp.Options{
		Shards: []backupapp.Shard{backupShard{store: db}}, Announce: app.Audit.Announce, Logger: discard,
	})
	t.Cleanup(func() {
		app.EndDownloads()
		app.Backups.Wait()
	})
	app.Engine.Use(out.notePanics)
	SetupMappings(app)

	// Every state a write needs exists before the replication breaks.
	create := func() *domain.Task {
		t.Helper()
		task, err := app.Scheduler.CreateTask(ctx, command, `{}`, 0, "https://example.com/ended", 1, "", "", "", time.Time{}, 0, tenant)
		must(err)
		return task
	}
	claim := func(want *domain.Task) string {
		t.Helper()
		task, ok, err := app.Scheduler.ClaimTask(ctx, worker, []domain.Command{command}, 600, 0, tenant)
		must(err)
		if !ok || task.ID != want.ID {
			t.Fatalf("claimed %+v, want %s", task, want.ID)
		}
		return task.ID
	}
	dead := claim(create())
	returned, err := app.Scheduler.NackTask(ctx, dead, worker, tenant, coretask.Nack{Reason: "boom"})
	must(err)
	if !returned.DeadLettered {
		t.Fatal("the last attempt did not dead-letter the task")
	}
	undelivered := giveUpCallback(t, outbox)
	finished := claim(create())
	_, err = app.Results.Submit(ctx, finished, domain.SubmitResultRequest{WorkerID: worker, TenantID: tenant, Status: domain.StatusCompleted, Result: map[string]any{}})
	must(err)
	moveEndBack(t, db, finished) // its retention is over
	held := claim(create())
	waiting := create().ID
	_, err = app.Queues.Pause(ctx, halted, tenant, "admin", "")
	must(err)
	_, _, err = app.Schedules.Upsert(ctx, tenant, "hourly", schedule.Spec{Cron: "@hourly", Command: command})
	must(err)
	ordered := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: "dlq"}
	_, _, _, err = app.Topics.Upsert(ctx, tenant, fanTopic, ordered)
	must(err)
	_, _, err = app.TopicSubscriptions.Upsert(ctx, tenant, fanTopic, fanBilling, ordered, nil)
	must(err)

	out.engine, out.trail = app.Engine, app.Audit
	if forwarder == nil {
		db.AttachReplicator(broken)
	}
	done := map[string]any{keyStatus: statusCompleted, keyResult: okResult}
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1, "deadLetterTopicRef": "dlq"}
	out.writes = map[string]writeRequest{
		"POST /v1/codeq/tasks":                             {pathTasks, "admin", map[string]any{keyCommand: command, keyPayload: 1}},
		"POST /v1/codeq/tasks/batch":                       {pathTasksBatch, "admin", map[string]any{keyTasks: []any{map[string]any{keyCommand: command, keyPayload: 1}, map[string]any{keyCommand: command, keyPayload: 2}}}},
		"POST /v1/codeq/topics/:topicName/publish":         {publishPath(fanTopic), "admin", map[string]any{keyPayload: 1, keyMessageID: "m-1"}},
		"POST /v1/codeq/tasks/:id/cancel":                  {pathTasks + "/" + waiting + "/cancel", "admin", nil},
		"POST /v1/codeq/tasks/claim":                       {pathClaim, worker, map[string]any{keyCommands: []string{command}}},
		"POST /v1/codeq/tasks/claim/batch":                 {pathClaim + "/batch", worker, map[string]any{keyCommands: []string{command}, "count": 1}},
		"POST /v1/codeq/tasks/:id/heartbeat":               {pathTasks + "/" + held + "/heartbeat", worker, map[string]any{}},
		"POST /v1/codeq/tasks/:id/progress":                {pathTasks + "/" + held + "/progress", worker, map[string]any{keyProgress: 1}},
		"POST /v1/codeq/tasks/:id/abandon":                 {pathTasks + "/" + held + "/abandon", worker, nil},
		"POST /v1/codeq/tasks/:id/nack":                    {pathTasks + "/" + held + "/nack", worker, map[string]any{}},
		"POST /v1/codeq/tasks/:id/defer":                   {pathTasks + "/" + held + "/defer", worker, map[string]any{}},
		"POST /v1/codeq/tasks/:id/result":                  {pathTasks + "/" + held + "/result", worker, done},
		"POST /v1/codeq/tasks/batch/results":               {pathTasks + "/batch/results", worker, map[string]any{keyResults: []any{map[string]any{fwdTaskID: held, keyStatus: statusCompleted, keyResult: okResult}}}},
		"PUT /v1/codeq/admin/topics/:topicName":            {pathAdmin + "/topics/events", "admin", policy},
		"DELETE /v1/codeq/admin/topics/:topicName":         {pathAdmin + "/topics/events?deletionPolicy=Delete", "admin", nil},
		"PUT /v1/codeq/admin/schedules/:name":              {pathAdmin + "/schedules/nightly", "admin", map[string]any{"cron": "@daily", keyCommand: command}},
		"DELETE /v1/codeq/admin/schedules/:name":           {pathAdmin + "/schedules/nightly", "admin", nil},
		"POST /v1/codeq/admin/schedules/:name/run":         {pathAdmin + "/schedules/hourly/run", "admin", nil},
		"POST /v1/codeq/admin/tasks/:id/requeue":           {pathAdminTask(dead) + "/requeue", "admin", nil},
		"DELETE /v1/codeq/admin/tasks/:id":                 {pathAdminTask(waiting), "admin", nil},
		"POST /v1/codeq/admin/queues/:command/dlq/requeue": {pathAdminQueues + "/" + command + "/dlq/requeue", "admin", nil},
		"POST /v1/codeq/admin/queues/:command/pause":       {pathAdminQueues + "/" + command + "/" + pauseAction, "admin", nil},
		"POST /v1/codeq/admin/queues/:command/resume":      {pathAdminQueues + "/" + halted + "/" + endOfPause, "admin", nil},
		"POST /v1/codeq/admin/queues/:command/purge":       {pathAdminQueues + "/" + command + "/" + purgeAction + "?state=ready", "admin", nil},
		"POST /v1/codeq/admin/tasks/cleanup":               {pathCleanup, "admin", nil},
		"POST /v1/codeq/admin/callbacks/:id/redeliver":     {pathCallbacks + "/" + undelivered + "/redeliver", "admin", nil},

		"PUT /v1/codeq/admin/topics/:topicName/subscriptions/:name":    {subscriptionPath(fanTopic, fanAudit), "admin", policy},
		"DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name": {subscriptionPath(fanTopic, fanBilling) + confirmDelete, "admin", nil},

		addsMember:    {pathAdmin + "/cluster/members", "operator", membership.Member{ID: "node-4", RaftAddr: "node-4:7000", HTTPAddr: "http://node-4"}},
		removesMember: {pathAdmin + "/cluster/members/node-3", "operator", nil},
		movesLead:     {pathAdmin + "/cluster/transfer", "operator", nil},
		takesStep:     {pathAdmin + "/cluster/node/groups/0", "operator", membership.Step{Action: membership.Demote, ID: "node-3", Cluster: failingCluster, After: failingFence}},
	}
	return out
}

// giveUpCallback gives up the only callback that an outbox has pending, and returns
// its ID.
func giveUpCallback(t *testing.T, outbox *pebblestore.Outbox) string {
	t.Helper()
	lanes, _, err := outbox.Lanes(callback.Lane{}, 2)
	if err != nil || len(lanes) != 1 {
		t.Fatalf("callbacks are pending for %+v, %v", lanes, err)
	}
	owed, _, err := outbox.Due(lanes[0].Lane, time.Time{}, time.Now(), 2, func(string) bool { return false })
	if err != nil || len(owed) != 1 {
		t.Fatalf("pending callbacks: %+v, %v", owed, err)
	}
	if _, kept, err := outbox.GiveUp(context.Background(), owed[0].Delivery, owed[0].Delivery); err != nil || !kept {
		t.Fatalf("give up %s: kept %v, %v", owed[0].ID, kept, err)
	}
	return owed[0].ID
}

func (a *replicatedApp) send(t *testing.T, method string, w writeRequest) *httptest.ResponseRecorder {
	t.Helper()
	body := ""
	if w.body != nil {
		raw, err := json.Marshal(w.body)
		if err != nil {
			t.Fatal(err)
		}
		body = string(raw)
	}
	req := httptest.NewRequest(method, w.path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+w.token)
	rec := httptest.NewRecorder()
	openapi.Check(t, a.engine).ServeHTTP(rec, req)
	return rec
}

// TestReplicationFailuresAreNeverTheClientsFault breaks the replication under
// one request of every route that writes.
func TestReplicationFailuresAreNeverTheClientsFault(t *testing.T) {
	app := newReplicatedApp(t)
	for _, tc := range []struct {
		name       string
		err        error
		want       *domain.Error
		status     int
		retryAfter string
	}{
		{"refused before it was written", &raft.ApplyError{Code: domain.ErrLeaderUnavailable, Cause: raft.ErrNotLeader}, domain.ErrLeaderUnavailable, http.StatusServiceUnavailable, "1"},
		{"lost while committing", &raft.ApplyError{Code: domain.ErrOutcomeUnknown, Cause: errors.New("leadership lost while committing log")}, domain.ErrOutcomeUnknown, http.StatusGatewayTimeout, ""},
	} {
		body, err := json.Marshal(tc.want)
		if err != nil {
			t.Fatal(err)
		}
		for _, route := range app.engine.Routes() {
			key := route.Method + " " + route.Path
			// A backup only reads. A node that is welcomed remembers that in its own
			// directory only. The one that keeps a record writes nothing but that, and no
			// request fails for the want of it.
			if route.Method == http.MethodGet || key == takesBackup || key == welcomesMember || key == keepsRecord {
				continue
			}
			write, known := app.writes[key]
			if !known {
				t.Errorf("%s: no request that writes; add one to newReplicatedApp", key)
				continue
			}
			*app.raft = failingRaft{err: tc.err}
			rec := app.send(t, route.Method, write)
			if !app.raft.lost {
				t.Errorf("%s, %s: the request wrote nothing: %d %s", key, tc.name, rec.Code, rec.Body.String())
			}
			// A batch create answers for each of its tasks. They are one write,
			// so its outcome is that of them all. A batch that was refused is
			// answered as a whole, because the new leader can take all of it.
			if key == "POST /v1/codeq/tasks/batch" && tc.want == domain.ErrOutcomeUnknown {
				if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), `"error":"outcome_unknown"`) != 2 || strings.Count(rec.Body.String(), `"error"`) != 2 {
					t.Errorf("%s, %s: %d %s; want both items unknown", key, tc.name, rec.Code, rec.Body.String())
				}
				continue
			}
			if goesOn(key) {
				if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" || !strings.Contains(rec.Body.String(), `"error":"leader_unavailable","message":"the change is not finished`) {
					t.Errorf("%s, %s: %d %s; want an answer that says to repeat it", key, tc.name, rec.Code, rec.Body.String())
				}
				continue
			}
			want := string(body)
			// What may be stored has a name, so that the publisher can repeat it.
			if key == "POST /v1/codeq/topics/:topicName/publish" && tc.want == domain.ErrOutcomeUnknown {
				want = strings.TrimSuffix(want, "}") + `,"messageId":"m-1"}`
			}
			if rec.Code != tc.status || rec.Body.String() != want || rec.Header().Get("Retry-After") != tc.retryAfter {
				t.Errorf("%s, %s: %d %s (Retry-After %q); want %d %s (Retry-After %q)", key, tc.name, rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"), tc.status, want, tc.retryAfter)
			}
		}
	}
	// Nothing was written, so the audit trail says nothing was done.
	if page, err := app.trail.List(t.Context(), audit.Query{AllTenants: true}); err != nil || len(page.Records) != 0 {
		t.Errorf("the audit trail has %+v, %v; want no record", page.Records, err)
	}
}

// TestLeaderThatLosesItsQuorumE2E writes to a real leader while both followers
// stop. The write that was in the log when the quorum went has an unknown
// outcome, and nothing invites a blind retry of it. The writes after it are
// refused before they are written, with a Retry-After.
func TestLeaderThatLosesItsQuorumE2E(t *testing.T) {
	parallelCluster(t)
	// The leader keeps its lease for a second after the last contact, so it
	// still takes the write that no follower confirms.
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig, raft: func(cfg *config.RaftConfig) {
		cfg.HeartbeatMS, cfg.ElectionMS, cfg.LeaderLeaseMS = 1000, 1000, 1000
	}})
	leader := c.waitLeaderOfAll(30 * time.Second)
	create := func() fwdResp {
		return c.call(leader, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, nil)
	}
	c.expect(create(), http.StatusAccepted, "", "create with a quorum")

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for _, node := range c.others(leader) {
			c.nodes[node].stop()
		}
	}()
	var first fwdResp
	if !wait.Poll(30*time.Second, func() bool {
		first = create()
		return first.status != http.StatusAccepted
	}) {
		t.Fatal("the leader still accepts creates without a quorum")
	}
	<-stopped
	c.expect(first, http.StatusGatewayTimeout, "outcome_unknown", "the create in the log when the quorum went")
	if got := first.header.Get(fwdRetryAfter); got != "" {
		t.Fatalf("outcome_unknown carries Retry-After %q", got)
	}
	// expect checks the Retry-After of leader_unavailable.
	c.expect(create(), http.StatusServiceUnavailable, fwdUnavailable, "a create without a leader")
}
