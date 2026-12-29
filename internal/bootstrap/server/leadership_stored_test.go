package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	callbacksapp "github.com/osvaldoandrade/codeq/internal/application/callbacks"
	queuesapp "github.com/osvaldoandrade/codeq/internal/application/queues"
	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A batch answers for every item, and the items of one batch fare differently
// when the leadership is in doubt: one was written, another was read from the
// store and nobody confirms that this node still leads. The rule the tests
// below hold the server to, over HTTP and on the streams:
//
//	no item that is in the store is answered with leader_unavailable.
//
// That code promises that nothing was written, so a client repeats the item,
// and a create that is repeated makes a second task.

const (
	unsureTenant  = "tenant-a"
	unsureWorker  = "worker-1"
	unsureCommand = "UNSURE"
)

// unsure is the Raft group of one shard, on a node that leads it. It takes
// every write. Whether a majority still takes the node for the leader is what
// the test says.
type unsure struct {
	raw     *pebbledb.DB
	leads   atomic.Bool
	asked   atomic.Int32
	writes  atomic.Int32
	observe chan bool
	// term counts the leaderships that have ended, and handsOver says that
	// this one ends with the next write that a majority takes.
	term      atomic.Uint64
	handsOver atomic.Bool
	// majority answers the node that asks whether it leads; nil means yes.
	majority atomic.Pointer[func(g *unsure) error]
}

func (g *unsure) IsLeader() bool                   { return g.leads.Load() }
func (g *unsure) LeaderHTTPAddr() string           { return "" }
func (g *unsure) LeadershipEpoch() uint64          { return 1 + g.term.Load() }
func (g *unsure) LeaderObservation() <-chan bool   { return g.observe }
func (g *unsure) Barrier(context.Context) error    { return nil }
func (g *unsure) SoleVoter() bool                  { return false }
func (g *unsure) answers(fn func(g *unsure) error) { g.majority.Store(&fn) }

func (g *unsure) ConfirmLeadership(context.Context) error {
	g.asked.Add(1)
	if answer := g.majority.Load(); answer != nil && *answer != nil {
		return (*answer)(g)
	}
	return nil
}

func (g *unsure) Replicate(repr []byte) error {
	_, err := g.ReplicateIn(repr)
	return err
}

func (g *unsure) ReplicateIn(repr []byte) (uint64, error) {
	term := g.LeadershipEpoch()
	if !g.leads.Load() {
		return 0, pebblestore.ErrNotLeader
	}
	b := g.raw.NewBatch()
	defer b.Close()
	if err := b.SetRepr(bytes.Clone(repr)); err != nil {
		return 0, err
	}
	if err := b.Commit(pebbledb.NoSync); err != nil {
		return 0, err
	}
	g.writes.Add(1)
	if g.handsOver.Load() {
		// A majority has the write, and the next thing the node does is to
		// hand the leadership over.
		g.leads.Store(false)
		g.term.Add(1)
	}
	return term, nil
}

// moved is the answer of a majority that has elected another leader.
func moved(g *unsure) error {
	g.leads.Store(false)
	return pebblestore.ErrNotLeader
}

// silent is the answer of a majority that does not answer in time. The node
// goes on leading.
func silent(*unsure) error { return context.DeadlineExceeded }

// unsureNode is a node with several shards, the HTTP API and both streams.
type unsureNode struct {
	t        *testing.T
	engine   http.Handler
	groups   []*unsure
	tasks    *pebblestore.ShardedTaskRepository
	outboxes pebblestore.Outboxes
	producer string
	worker   string
}

func newUnsureNode(t *testing.T, shards int) *unsureNode {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	n := &unsureNode{t: t}
	discard := slog.New(slog.DiscardHandler)
	var leadership []leaderforward.Leadership
	var taskShards []*pebblestore.TaskRepository
	var resultShards []*pebblestore.ResultRepository
	var dbs []*pebblestore.DB
	for range shards {
		db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
		must(err)
		t.Cleanup(func() { _ = db.Close() })
		g := &unsure{raw: db.Raw(), observe: make(chan bool)}
		g.leads.Store(true)
		t.Cleanup(func() { close(g.observe) })
		db.AttachReplicator(g)
		tasks, err := pebblestore.OpenTaskRepository(db, time.UTC, "fixed", 1, 5)
		must(err)
		db.SetCallbackOutbox(func() bool { return true })
		n.outboxes = append(n.outboxes, pebblestore.NewOutbox(db))
		n.groups = append(n.groups, g)
		leadership = append(leadership, db)
		taskShards = append(taskShards, tasks)
		resultShards = append(resultShards, pebblestore.NewResultRepository(db, time.UTC))
		dbs = append(dbs, db)
	}
	queueStates, err := pebblestore.OpenQueueStateStore(dbs[0])
	must(err)
	topics, always := pebblestore.NewTopicStore(dbs[0], dbs[1:]...), func() error { return nil }
	n.tasks, err = pebblestore.NewShardedTaskRepository(taskShards)
	must(err)
	results, err := pebblestore.NewShardedResultRepository(resultShards)
	must(err)
	free, err := ports.Free(2)
	must(err)
	n.producer, n.worker = "127.0.0.1:"+strconv.Itoa(free[0]), "127.0.0.1:"+strconv.Itoa(free[1])
	cfg := &config.Config{ProducerStreamAddr: n.producer, WorkerStreamAddr: n.worker, DefaultLeaseSeconds: 60}
	scheduler := services.NewSchedulerService(n.tasks, nil, time.UTC, time.Now, 60, 50, 3, "fixed", 1, 900,
		services.WithCancellation(always))
	app := &Application{
		Config:    cfg,
		Engine:    (&pebbleRuntime{cfg: cfg, logger: discard}).httpEngine(),
		Scheduler: scheduler,
		Results:   services.NewResultsService(results, nil, discard, time.Now, time.UTC),
		Queues:    queuesapp.NewService(queueStates, taskShards[0], always, discard, time.Now),
		Topics:    topicsapp.NewService(topics, time.Now),
		Schedules: schedulesapp.NewService(pebblestore.NewScheduleStore(dbs[0]), schedulesapp.ParseCron, time.Now, schedulesapp.WithTasks(scheduler)),
		Audit:     auditapp.NewTrail(pebblestore.NewAuditStore(dbs[0]), func() bool { return true }, time.Now, discard),
		Callbacks: callbacksapp.NewService(n.outboxes, func() error { return nil }),
		Logger:    discard,
		ProducerValidator: claimsByToken{"producer": {
			Subject: "producer", Scopes: []string{"codeq:admin"}, Raw: map[string]any{"tenantId": unsureTenant},
		}},
		WorkerValidator: claimsByToken{unsureWorker: {
			Subject: unsureWorker, EventTypes: []string{"*"}, Raw: map[string]any{"tenantId": unsureTenant},
			Scopes: []string{"codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result"},
		}},
		LeaderForward: leaderforward.New(leaderforward.Config{SelfID: "node-1", Groups: leadership, Logger: discard}),

		TopicSubscriptions: topicsapp.NewSubscriptions(topics, n.tasks, always, discard, time.Now),
		Messages:           topicsapp.NewPublisher(pebblestore.NewPublisher(topics, taskShards...), nil, limits.Limits{}, always, time.Now),
	}
	SetupMappings(app)
	n.engine = openapi.Check(t, app.Engine)
	for _, start := range []func() (*grpcServerHandle, error){
		func() (*grpcServerHandle, error) {
			return startProducerStreamServer(cfg, app.Scheduler, app.Messages, nil, nil, app.ProducerValidator, nil, app.Readiness, nil, app.LeaderForward.Groups(), discard)
		},
		func() (*grpcServerHandle, error) {
			return startWorkerStreamServer(cfg, app.Scheduler, app.Results, nil, app.WorkerValidator, app.ProducerValidator, nil, nil, app.Readiness, nil, app.LeaderForward.Groups(), discard)
		},
	} {
		stream, err := start()
		must(err)
		t.Cleanup(stream.srv.Stop)
	}
	return n
}

// shardOf is where the store keeps what a key names.
func (n *unsureNode) shardOf(key string) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum64() % uint64(len(n.groups)))
}

// nameOn returns a task ID that the store keeps on a shard.
func (n *unsureNode) nameOn(shard int, name string) string {
	for i := 0; ; i++ {
		if id := fmt.Sprintf("%s-%d", name, i); n.shardOf(id) == shard {
			return id
		}
	}
}

// dedupOn returns a deduplication key whose task the store keeps on a shard.
func (n *unsureNode) dedupOn(shard int) string {
	for i := 0; ; i++ {
		key := fmt.Sprintf("order-%d", i)
		if n.shardOf(string(pebblestore.KeyDedupe(unsureCommand, unsureTenant, key))) == shard {
			return key
		}
	}
}

func (n *unsureNode) call(method, path, token string, body any) (int, map[string]any, string) {
	n.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		n.t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	n.engine.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func named(id string) map[string]any {
	return map[string]any{keyCommand: unsureCommand, keyPayload: map[string]any{"k": "v"}, fwdTaskID: id}
}

func deduplicated(key string) map[string]any {
	return map[string]any{keyCommand: unsureCommand, keyPayload: map[string]any{"k": "v"}, "deduplicationKey": key}
}

// create makes one task while nothing is in doubt.
func (n *unsureNode) create(body map[string]any) string {
	n.t.Helper()
	status, task, raw := n.call(http.MethodPost, pathTasks, "producer", body)
	if status != http.StatusAccepted {
		n.t.Fatalf("create: %d %s", status, raw)
	}
	id, _ := task[keyID].(string)
	return id
}

// claim leases the tasks to the worker, which are all that wait.
func (n *unsureNode) claim(ids ...string) {
	n.t.Helper()
	for range ids {
		status, task, raw := n.call(http.MethodPost, pathClaim, unsureWorker, map[string]any{keyCommands: []string{unsureCommand}, fwdLease: 120})
		if id, _ := task[keyID].(string); status != http.StatusOK || !slices.Contains(ids, id) {
			n.t.Fatalf("claim: %d %s, want one of %v", status, raw, ids)
		}
	}
}

// stored reports whether the store holds a task, and its status.
func (n *unsureNode) stored(id string) (domain.TaskStatus, bool) {
	n.t.Helper()
	task, err := n.tasks.Get(context.Background(), id)
	if errors.Is(err, domain.ErrTaskNotFound) {
		return "", false
	}
	if err != nil {
		n.t.Fatalf("read %s: %v", id, err)
	}
	return task.Status, true
}

// itemAnswer is what one item of a batch was answered with: the code of its
// refusal, or "" and the task.
type itemAnswer struct{ code, task string }

// createBatch sends creates as one batch, over HTTP or on the producer
// stream, and returns the answer to each.
func (n *unsureNode) createBatch(transport string, items []map[string]any) []itemAnswer {
	n.t.Helper()
	if transport == "the producer stream" {
		return n.createBatchOnStream(items)
	}
	status, body, raw := n.call(http.MethodPost, fwdBatchPath, "producer", map[string]any{"tasks": items})
	if status != http.StatusOK {
		n.t.Fatalf("the batch was answered as a whole: %d %s", status, raw)
	}
	list, _ := body[fwdResults].([]any)
	if len(list) != len(items) {
		n.t.Fatalf("%d answers for %d items: %s", len(list), len(items), raw)
	}
	answers := make([]itemAnswer, len(list))
	for i, entry := range list {
		item, _ := entry.(map[string]any)
		answers[i].code, _ = item["error"].(string)
		if task, ok := item["task"].(map[string]any); ok {
			answers[i].task, _ = task[keyID].(string)
		}
	}
	return answers
}

func (n *unsureNode) dial(addr string) *grpc.ClientConn {
	n.t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (n *unsureNode) createBatchOnStream(items []map[string]any) []itemAnswer {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	stream, err := producerv1.NewProducerStreamClient(n.dial(n.producer)).Stream(ctx)
	if err != nil {
		n.t.Fatal(err)
	}
	send := func(ev *producerv1.ProducerEvent) *producerv1.ServerEvent {
		n.t.Helper()
		if err := stream.Send(ev); err != nil {
			n.t.Fatal(err)
		}
		answer, err := stream.Recv()
		if err != nil {
			n.t.Fatal(err)
		}
		return answer
	}
	if hello := send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "producer"}}}); hello.GetHelloAck() == nil {
		n.t.Fatalf("hello was answered with %v", hello)
	}
	batch := &producerv1.CreateTaskBatch{}
	for i, item := range items {
		task := &producerv1.CreateTask{Seq: uint64(i + 1), Command: unsureCommand, Payload: []byte(`{"k":"v"}`)}
		task.TaskId, _ = item[fwdTaskID].(string)
		task.DeduplicationKey, _ = item["deduplicationKey"].(string)
		batch.Tasks = append(batch.Tasks, task)
	}
	acks := send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_CreateBatch{CreateBatch: batch}}).GetCreateAckBatch().GetAcks()
	if len(acks) != len(items) {
		n.t.Fatalf("%d acks for %d items", len(acks), len(items))
	}
	answers := make([]itemAnswer, len(acks))
	for _, ack := range acks {
		answers[ack.Seq-1] = itemAnswer{code: ack.GetRefusal().GetCode(), task: ack.TaskId}
	}
	return answers
}

// holdsTheRule fails for an item that is in the store and was answered as if
// nothing had been written.
func (n *unsureNode) holdsTheRule(what string, id string, answer itemAnswer) {
	n.t.Helper()
	if _, there := n.stored(id); there && answer.code == domain.ErrLeaderUnavailable.Code {
		n.t.Errorf("%s: %s is in the store and was answered with leader_unavailable", what, id)
	}
}

var batchTransports = []string{"HTTP", "the producer stream"}

// Several shards. One item joins a task on a shard whose leadership moves
// before anybody confirms it. The items around it are written to a shard that
// this node leads without a doubt.
func TestABatchKeepsWhatItStoredWhenAnotherShardIsLost(t *testing.T) {
	for _, transport := range batchTransports {
		t.Run(transport, func(t *testing.T) {
			const here, lost = 0, 1
			n := newUnsureNode(t, 2)
			key := n.dedupOn(lost)
			waiting := n.create(deduplicated(key))
			n.groups[lost].answers(moved)

			ids := []string{n.nameOn(here, "first"), "", n.nameOn(here, "third"), n.nameOn(here, "fourth"), n.nameOn(here, "fifth")}
			items := []map[string]any{named(ids[0]), deduplicated(key), named(ids[2]), named(ids[3]), named(ids[4])}
			answers := n.createBatch(transport, items)

			for i, id := range ids {
				if id == "" {
					continue
				}
				n.holdsTheRule(fmt.Sprintf("item %d", i), id, answers[i])
				if _, there := n.stored(id); !there || answers[i].task != id || answers[i].code != "" {
					t.Errorf("item %d: answered %+v, in the store: %t; want the task %s, stored", i, answers[i], there, id)
				}
			}
			// The item in the middle was read from the shard that is lost.
			// Nothing was written for it, and it says so.
			if answers[1].code != domain.ErrLeaderUnavailable.Code || answers[1].task != "" {
				t.Errorf("the item that joined %s on the lost shard was answered %+v, want leader_unavailable", waiting, answers[1])
			}
			if got := [2]int32{n.groups[here].asked.Load(), n.groups[lost].asked.Load()}; got != [2]int32{0, 1} {
				t.Errorf("the shards were asked %v times, want only the lost one, once", got)
			}
		})
	}
}

// One shard. The first item and the last one wrote nothing, and the one between them
// did. A majority took that write after the batch came in, which confirms the
// leadership for the others too. So nobody is asked, which would get no answer.
func TestAWriteOfABatchConfirmsWhatTheOthersRead(t *testing.T) {
	for _, transport := range batchTransports {
		t.Run(transport, func(t *testing.T) {
			n := newUnsureNode(t, 1)
			replayed := n.create(named("there-already"))
			key := n.dedupOn(0)
			waiting := n.create(deduplicated(key))
			n.groups[0].answers(silent)

			answers := n.createBatch(transport, []map[string]any{named(replayed), named("new"), deduplicated(key)})

			for i, want := range []string{replayed, "new", waiting} {
				if answers[i].task != want || answers[i].code != "" {
					t.Errorf("item %d was answered %+v, want the task %s", i, answers[i], want)
				}
			}
			if _, there := n.stored("new"); !there {
				t.Error("the new task is not in the store")
			}
			if got := n.groups[0].asked.Load(); got != 0 {
				t.Errorf("the node asked %d times, although the batch had written", got)
			}
		})
	}
}

// TestABatchIsOneWriteForEachShard: fifty tasks cost each shard that they go to what a
// single one costs it, and they wait there in the order of the batch.
func TestABatchIsOneWriteForEachShard(t *testing.T) {
	for _, transport := range batchTransports {
		for _, shards := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s, %d shards", transport, shards), func(t *testing.T) {
				n := newUnsureNode(t, shards)
				answers := n.createBatch(transport, slices.Repeat([]map[string]any{{keyCommand: unsureCommand, keyPayload: map[string]any{"k": "v"}}}, 50))
				created := make([][]string, shards)
				for i, answer := range answers {
					if answer.code != "" {
						t.Fatalf("item %d was answered %+v", i, answer)
					}
					shard := n.shardOf(answer.task)
					created[shard] = append(created[shard], answer.task)
				}
				for shard, g := range n.groups {
					if got := g.writes.Load(); got != 1 {
						t.Errorf("shard %d took %d writes, want one", shard, got)
					}
				}
				tasks, err := n.tasks.ClaimMany(context.Background(), unsureWorker, []domain.Command{unsureCommand}, 60, len(answers), len(answers), 3, unsureTenant)
				if err != nil {
					t.Fatal(err)
				}
				claimed := make([][]string, shards)
				for _, task := range tasks {
					shard := n.shardOf(task.ID)
					claimed[shard] = append(claimed[shard], task.ID)
				}
				if !reflect.DeepEqual(claimed, created) {
					t.Errorf("the tasks come in the order\n%v\nof the shards, want that of the batch\n%v", claimed, created)
				}
			})
		}
	}
}

// A batch of which nothing is stored and whose refusals nobody confirms goes
// to the leader as a whole, like any batch that no leader took.
func TestABatchOfUnconfirmedAnswersGoesToTheLeader(t *testing.T) {
	n := newUnsureNode(t, 1)
	replayed := n.create(named("there-already"))
	n.groups[0].answers(moved)
	status, body, raw := n.call(http.MethodPost, fwdBatchPath, "producer", map[string]any{"tasks": []any{named(replayed), named(replayed)}})
	if status != http.StatusServiceUnavailable || body["error"] != domain.ErrLeaderUnavailable.Code {
		t.Fatalf("a batch of replays on a node that was replaced: %d %s, want 503 leader_unavailable for the batch", status, raw)
	}
}

// ------------------------------------------------------------------ results

// resultBatch sends results as one batch, over HTTP or on the worker stream.
func (n *unsureNode) resultBatch(transport string, ids []string) []itemAnswer {
	n.t.Helper()
	if transport == "the worker stream" {
		return n.resultBatchOnStream(ids)
	}
	var items []any
	for _, id := range ids {
		items = append(items, map[string]any{fwdTaskID: id, keyStatus: statusCompleted, keyResult: okResult})
	}
	status, body, raw := n.call(http.MethodPost, fwdBatchResult, unsureWorker, map[string]any{fwdResults: items})
	if status != http.StatusOK {
		n.t.Fatalf("the batch was answered as a whole: %d %s", status, raw)
	}
	list, _ := body[fwdResults].([]any)
	if len(list) != len(ids) {
		n.t.Fatalf("%d answers for %d results: %s", len(list), len(ids), raw)
	}
	answers := make([]itemAnswer, len(list))
	for i, entry := range list {
		item, _ := entry.(map[string]any)
		answers[i].code, _ = item["error"].(string)
		answers[i].task, _ = item[fwdTaskID].(string)
	}
	return answers
}

func (n *unsureNode) resultBatchOnStream(ids []string) []itemAnswer {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	stream, err := workerv1.NewWorkerStreamClient(n.dial(n.worker)).Stream(ctx)
	if err != nil {
		n.t.Fatal(err)
	}
	send := func(ev *workerv1.WorkerEvent) *workerv1.ServerEvent {
		n.t.Helper()
		if err := stream.Send(ev); err != nil {
			n.t.Fatal(err)
		}
		answer, err := stream.Recv()
		if err != nil {
			n.t.Fatal(err)
		}
		return answer
	}
	if hello := send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: unsureWorker}}}); hello.GetHelloAck() == nil {
		n.t.Fatalf("hello was answered with %v", hello)
	}
	batch := &workerv1.ResultBatch{}
	for _, id := range ids {
		batch.Results = append(batch.Results, &workerv1.Result{TaskId: id, Status: statusCompleted, ResultJson: []byte(`{"ok":true}`)})
	}
	acks := send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: batch}}).GetResultAckBatch().GetAcks()
	if len(acks) != len(ids) {
		n.t.Fatalf("%d acks for %d results", len(acks), len(ids))
	}
	answers := make([]itemAnswer, len(acks))
	for i, ack := range acks {
		answers[i] = itemAnswer{code: ack.GetRefusal().GetCode(), task: ack.TaskId}
	}
	return answers
}

// The results of a batch are decided together, shard by shard. Those without
// an error are stored and stay acknowledged. A refusal was read from the
// store: on a shard whose leadership nobody confirms it becomes the refusal
// of a node that does not lead, and the results beside it keep their answer.
func TestAStoredResultIsNeverTakenBack(t *testing.T) {
	for _, transport := range []string{"HTTP", "the worker stream"} {
		t.Run(transport, func(t *testing.T) {
			const here, lost = 0, 1
			n := newUnsureNode(t, 2)
			first, second, done := n.nameOn(here, "first"), n.nameOn(here, "second"), n.nameOn(lost, "done")
			for _, id := range []string{first, second, done} {
				n.create(named(id))
			}
			n.claim(first, second, done)
			// This one has its result already, so another is refused.
			if answers := n.resultBatch("HTTP", []string{done}); answers[0].code != "" {
				t.Fatalf("the first result of %s: %+v", done, answers[0])
			}
			n.groups[lost].answers(silent)

			ids := []string{first, done, second}
			answers := n.resultBatch(transport, ids)

			for i, id := range []string{first, second} {
				answer := answers[2*i]
				if status, _ := n.stored(id); status == domain.StatusCompleted && answer.code == domain.ErrLeaderUnavailable.Code {
					t.Errorf("the result of %s is in the store and was answered with leader_unavailable", id)
				}
				if status, _ := n.stored(id); status != domain.StatusCompleted || answer.code != "" {
					t.Errorf("the result of %s was answered %+v and its task is %s, want it stored and acknowledged", id, answer, status)
				}
			}
			if answers[1].code != domain.ErrLeaderUnavailable.Code {
				t.Errorf("the refusal from the shard that nobody confirmed was answered %+v, want leader_unavailable", answers[1])
			}
		})
	}
}

// On one shard a result that is stored is a write that a majority took after
// the batch came in. That confirms the leadership, and the refusal beside it
// stands as what it is.
func TestAResultThatIsStoredConfirmsTheRefusalBesideIt(t *testing.T) {
	for _, transport := range []string{"HTTP", "the worker stream"} {
		t.Run(transport, func(t *testing.T) {
			n := newUnsureNode(t, 1)
			n.create(named("held"))
			n.create(named("done"))
			n.claim("held", "done")
			if answers := n.resultBatch("HTTP", []string{"done"}); answers[0].code != "" {
				t.Fatalf("the first result: %+v", answers[0])
			}
			n.groups[0].answers(silent)
			answers := n.resultBatch(transport, []string{"done", "held"})
			if answers[0].code != domain.ErrTaskNotInProgress.Code || answers[1].code != "" {
				t.Errorf("answered %+v, want the refusal of the second result of one task and the other result stored", answers)
			}
			if got := n.groups[0].asked.Load(); got != 0 {
				t.Errorf("the node asked %d times, although it had written", got)
			}
		})
	}
}

// Every result of the batch is refused from the store, and nobody confirms
// that this node leads: nothing was written, so the leader gets the batch.
func TestABatchOfUnconfirmedRefusalsGoesToTheLeader(t *testing.T) {
	n := newUnsureNode(t, 1)
	done := n.create(named("done"))
	n.claim(done)
	if answers := n.resultBatch("HTTP", []string{done}); answers[0].code != "" {
		t.Fatalf("the first result: %+v", answers[0])
	}
	n.groups[0].answers(moved)
	var items []any
	for range 2 {
		items = append(items, map[string]any{fwdTaskID: done, keyStatus: statusCompleted, keyResult: okResult})
	}
	status, body, raw := n.call(http.MethodPost, fwdBatchResult, unsureWorker, map[string]any{fwdResults: items})
	if status != http.StatusServiceUnavailable || body["error"] != domain.ErrLeaderUnavailable.Code {
		t.Fatalf("a batch of refusals on a node that was replaced: %d %s, want 503 leader_unavailable for the batch", status, raw)
	}
}

var _ auth.Validator = claimsByToken(nil)

// ----------------------------------------------------------------- handover

// A node hands the leadership of a shard over in the middle of traffic. For a
// request whose write a majority took just before, that changes nothing: the
// write is in the store and the answer says so. It is not given to the new
// leader to be done again, where a purge would be answered with nothing purged.
//
// The node of this test has no other to give a request to, so one that it
// gave away comes back as leader_unavailable.
func TestAWriteKeepsItsAnswerWhenTheLeadershipEndsRightAfter(t *testing.T) {
	n := newUnsureNode(t, 1)
	g := n.groups[0]
	of := func(id, action string) string { return pathTasks + "/" + id + "/" + action }
	done := map[string]any{keyStatus: statusCompleted, keyResult: okResult}

	// The world before: a task for every action of a worker, one to cancel,
	// two dead letters, a callback that was given up, a topic, a schedule and a
	// paused queue.
	actions := []string{"result", "batch-result", "nack", "heartbeat", "abandon", "defer", "progress", "dead", "dead-too", "callback"}
	held := map[string]string{}
	var ids []string
	for _, action := range actions {
		body := named("held-for-" + action)
		body["maxAttempts"] = 1
		if action == "callback" {
			body[keyWebhook] = "https://example.com/ended"
		}
		held[action] = n.create(body)
		ids = append(ids, held[action])
	}
	n.claim(ids...)
	for _, dead := range []string{held["dead"], held["dead-too"]} {
		if status, _, raw := n.call(http.MethodPost, of(dead, "nack"), unsureWorker, map[string]any{"reason": "boom"}); status != http.StatusOK {
			t.Fatalf("nack %s: %d %s", dead, status, raw)
		}
	}
	if status, _, raw := n.call(http.MethodPost, of(held["callback"], "result"), unsureWorker, done); status != http.StatusOK {
		t.Fatalf("finish %s: %d %s", held["callback"], status, raw)
	}
	undelivered := giveUpCallback(t, n.outboxes[0])
	toCancel := n.create(named("to-cancel"))
	before := []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, pathAdmin + "/topics/old-topic", formerPolicy(5)},
		{http.MethodPut, topicPath(fanTopic), formerPolicy(5)},
		{http.MethodPut, subscriptionPath(fanTopic, fanBilling), formerPolicy(5)},
		{http.MethodPut, pathSchedules + "/old-schedule", formerCron("@yearly")},
		{http.MethodPost, pathAdminQueues + "/UNSURE_PAUSED/pause", nil},
	}
	for _, b := range before {
		if status, _, raw := n.call(b.method, b.path, "producer", b.body); status >= http.StatusMultipleChoices {
			t.Fatalf("%s %s: %d %s", b.method, b.path, status, raw)
		}
	}

	writes := []struct {
		name, token, method, path string
		body                      any
	}{
		{"a create", "producer", http.MethodPost, pathTasks, named("new")},
		{"a batch of one create", "producer", http.MethodPost, fwdBatchPath, map[string]any{"tasks": []any{named("new-in-a-batch")}}},
		{"a cancel", "producer", http.MethodPost, of(toCancel, "cancel"), nil},
		{"a result", unsureWorker, http.MethodPost, of(held["result"], "result"), done},
		{"a batch of one result", unsureWorker, http.MethodPost, fwdBatchResult, map[string]any{fwdResults: []any{
			map[string]any{fwdTaskID: held["batch-result"], keyStatus: statusCompleted, keyResult: okResult},
		}}},
		{"a nack", unsureWorker, http.MethodPost, of(held["nack"], "nack"), map[string]any{fwdDelay: 1}},
		{"a heartbeat", unsureWorker, http.MethodPost, of(held["heartbeat"], "heartbeat"), map[string]any{fwdExtend: 30}},
		{"an abandon", unsureWorker, http.MethodPost, of(held["abandon"], "abandon"), nil},
		{"a deferral", unsureWorker, http.MethodPost, of(held["defer"], "defer"), map[string]any{fwdDelay: 1}},
		{"a progress report", unsureWorker, http.MethodPost, of(held["progress"], "progress"), map[string]any{"progress": map[string]any{"done": 1}}},
		{"the pause of a queue", "producer", http.MethodPost, pathAdminQueues + "/UNSURE_RUNNING/pause", nil},
		{"the resume of a queue", "producer", http.MethodPost, pathAdminQueues + "/UNSURE_PAUSED/resume", nil},
		{"the requeue of a dead letter", "producer", http.MethodPost, pathAdmin + "/tasks/" + held["dead"] + "/requeue", nil},
		{"the deletion of a dead letter", "producer", http.MethodDelete, pathAdmin + "/tasks/" + held["dead-too"], nil},
		{"the redelivery of a callback", "producer", http.MethodPost, pathCallbacks + "/" + undelivered + "/redeliver", nil},
		{"a new topic", "producer", http.MethodPut, pathAdmin + "/topics/new-topic", formerPolicy(5)},
		{"the deletion of a topic", "producer", http.MethodDelete, pathAdmin + "/topics/old-topic?deletionPolicy=Delete", nil},
		{"a publish", "producer", http.MethodPost, publishPath(fanTopic), map[string]any{keyPayload: 1}},
		{"a new subscription", "producer", http.MethodPut, subscriptionPath(fanTopic, fanAudit), formerPolicy(5)},
		{"the deletion of a subscription", "producer", http.MethodDelete, subscriptionPath(fanTopic, fanAudit) + confirmDelete, nil},
		{"a new schedule", "producer", http.MethodPut, pathSchedules + "/new-schedule", formerCron("@yearly")},
		{"the deletion of a schedule", "producer", http.MethodDelete, pathSchedules + "/old-schedule", nil},
	}
	for _, w := range writes {
		ended := g.term.Load()
		g.handsOver.Store(true)
		status, body, raw := n.call(w.method, w.path, w.token, w.body)
		g.handsOver.Store(false)
		if g.term.Load() == ended {
			t.Errorf("%s wrote nothing, so this test shows nothing about it: %d %s", w.name, status, raw)
		}
		if status >= http.StatusMultipleChoices {
			t.Errorf("%s was written and answered with %d %s", w.name, status, raw)
		}
		if list, _ := body[fwdResults].([]any); len(list) == 1 {
			if item, _ := list[0].(map[string]any); item["error"] != nil {
				t.Errorf("%s was written and its item answered with %v", w.name, item["error"])
			}
		}
		// The node wins the leadership back, for the next request.
		g.leads.Store(true)
	}
	if got := g.asked.Load(); got != 0 {
		t.Errorf("the node asked a majority %d times, although every request had written", got)
	}
}
