package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/raft"
	taskshttp "github.com/osvaldoandrade/codeq/internal/server/http/tasks"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// What a publish on several shards can meet, which one shard does not know: a part
// of them with another leader, and a part of them that fails (ADR 0025).

const codeIncomplete = "publish_incomplete"

// Several shards have a leader each. Whoever publishes needs the lead of all shards
// that get a task, so a publish works while one node leads them, and is refused as a
// whole while two nodes share them.
func TestPublishWithSeveralLeaders(t *testing.T) {
	parallelCluster(t)
	// The hash that spreads the tasks never puts the ones for billing and search on
	// the same of two shards, whatever the message is called.
	together := false // two leaders stay two
	c := startForwardCluster(t, fwdOptions{shards: 2, httpPeers: true, base: staticForwardConfig, raft: func(cfg *config.RaftConfig) {
		cfg.KeepLeadersTogether = &together
	}})
	c.waitClusterVersion(clusterversion.Build().Max)
	first := c.waitLeaderOfAll(wakeupTimeout)
	c.subscribe(first, fanBilling, fanSearch)
	order := map[string]any{keyMessageID: "order-1"}
	for node := range c.nodes {
		c.publish(node, order, fanBilling, fanSearch)
	}

	other := c.others(first)[0]
	c.lead(1, other)
	for node := range c.nodes {
		for _, fields := range []map[string]any{order, {keyMessageID: "order-2"}, nil} {
			r := c.call(node, http.MethodPost, publishPath(fanTopic), fwdToken, message(fields), nil)
			c.expect(r, http.StatusServiceUnavailable, fwdUnavailable, "publish while two nodes share the shards")
		}
	}
	for _, name := range []string{fanBilling, fanSearch} {
		if r := c.call(first, http.MethodGet, pathTasks+"/order-2:"+name, fwdToken, nil, nil); r.status != http.StatusNotFound {
			t.Fatalf("a refused publish left a task: %d %s", r.status, r.raw)
		}
	}

	c.lead(0, other)
	c.waitTogether(other)
	for node := range c.nodes {
		c.publish(node, order, fanBilling, fanSearch)
		c.publish(node, map[string]any{keyMessageID: "order-2"}, fanBilling, fanSearch)
	}
}

// The first shard has the list of the subscriptions. While nobody confirms that this
// node leads it, a message is not stored on another shard either: the leader of the
// first may have a subscription by now that this node does not know. The publisher
// hears that no leader took the message, and under which ID to publish it again.
func TestPublishStoresNothingWhileTheCatalogIsInDoubt(t *testing.T) {
	const catalog, elsewhere = 0, 1
	for _, transport := range batchTransports {
		t.Run(transport, func(t *testing.T) {
			n := newUnsureNode(t, 2)
			for _, path := range []string{topicPath(fanTopic), subscriptionPath(fanTopic, fanBilling)} {
				if status, _, raw := n.call(http.MethodPut, path, "producer", limitedPolicy(nil)); status != http.StatusCreated {
					t.Fatalf("%s: %d %s", path, status, raw)
				}
			}
			var id string
			for i := 0; id == "" || n.shardOf(id+":"+fanBilling) != elsewhere; i++ {
				id = fmt.Sprintf("order-%d", i)
			}

			n.groups[catalog].answers(silent)
			if code, named := n.publish(transport, id); code != fwdUnavailable || named != id {
				t.Errorf("the publish was answered with %q for %q, want %s for %s", code, named, fwdUnavailable, id)
			}
			if _, there := n.stored(id + ":" + fanBilling); there {
				t.Error("the refused publish has stored a task")
			}
			n.groups[catalog].answers(nil)
			if code, named := n.publish(transport, id); code != "" || named != id {
				t.Errorf("once a majority answers, the publish gets %q for %q", code, named)
			}
			if _, there := n.stored(id + ":" + fanBilling); !there {
				t.Error("the publish has stored nothing")
			}
			if got := [2]int32{n.groups[catalog].asked.Load(), n.groups[elsewhere].asked.Load()}; got != [2]int32{2, 0} {
				t.Errorf("the shards were asked %v times, want the one with the catalog once for each publish", got)
			}
		})
	}
}

// publish gives a message to fanTopic, over HTTP or on the producer stream. It returns
// the code of the refusal, or "", and the ID of the message.
func (n *unsureNode) publish(transport, id string) (code, message string) {
	n.t.Helper()
	if transport == "HTTP" {
		_, body, _ := n.call(http.MethodPost, publishPath(fanTopic), "producer", map[string]any{keyMessageID: id, keyPayload: 1})
		code, _ = body[keyError].(string)
		message, _ = body[keyMessageID].(string)
		return code, message
	}
	send, err := publisherAt(n.t.Context(), n.t, n.producer, "producer")
	if err != nil {
		n.t.Fatal(err)
	}
	ack, err := send(&producerv1.Publish{Topic: fanTopic, MessageId: id, Payload: []byte(`1`)})
	if err != nil {
		n.t.Fatal(err)
	}
	return ack.GetRefusal().GetCode(), ack.GetMessageId()
}

// shardRaft stands in for the Raft group of a shard that this node leads. While err
// is set every write ends with it.
type shardRaft struct {
	db  *pebblestore.DB
	err error
}

func (r *shardRaft) IsLeader() bool         { return true }
func (r *shardRaft) LeaderHTTPAddr() string { return "" }

func (r *shardRaft) Replicate(repr []byte) error {
	if r.err != nil {
		return r.err
	}
	b := r.db.Raw().NewBatch()
	defer func() { _ = b.Close() }()
	if err := b.SetRepr(slices.Clone(repr)); err != nil {
		return err
	}
	return b.Commit(nil)
}

// fanOut publishes to the subscriptions names of fanTopic over HTTP, on shards that a
// test can break.
type fanOut struct {
	*replicatedApp
	groups []*shardRaft
	tasks  *pebblestore.ShardedTaskRepository
	names  []string
}

const fanOutTenant = "acme"

func newFanOut(t *testing.T, shards int, names ...string) *fanOut {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	f := &fanOut{names: names}
	var dbs []*pebblestore.DB
	var repos []*pebblestore.TaskRepository
	for range shards {
		db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
		must(err)
		t.Cleanup(func() { _ = db.Close() })
		group := &shardRaft{db: db}
		db.AttachReplicator(group)
		repo, err := pebblestore.OpenTaskRepository(db, time.UTC, "fixed", 1, 5)
		must(err)
		f.groups, dbs, repos = append(f.groups, group), append(dbs, db), append(repos, repo)
	}
	var err error
	f.tasks, err = pebblestore.NewShardedTaskRepository(repos)
	must(err)

	topics, always := pebblestore.NewTopicStore(dbs[0], dbs[1:]...), func() error { return nil }
	policy := queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 5, DeadLetterTopicRef: "dlq"}
	_, _, _, err = topicsapp.NewService(topics, time.Now).Upsert(t.Context(), fanOutTenant, fanTopic, policy)
	must(err)
	subscriptions := topicsapp.NewSubscriptions(topics, f.tasks, always, slog.New(slog.DiscardHandler), time.Now)
	for _, name := range names {
		_, _, err = subscriptions.Upsert(t.Context(), fanOutTenant, fanTopic, name, policy, nil)
		must(err)
	}

	admin := claimsByToken{"admin": {Subject: "admin", Scopes: []string{"codeq:admin"}, Raw: map[string]any{"tenantId": fanOutTenant}}}
	messages := topicsapp.NewPublisher(pebblestore.NewPublisher(topics, repos...), nil, limits.Limits{}, always, time.Now)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(middleware.RequestIDMiddleware(), middleware.AuthMiddleware(admin, &config.Config{}))
	engine.POST(publishPath(":topicName"), taskshttp.NewPublishController(messages).Handle)
	f.replicatedApp = &replicatedApp{engine: engine}
	return f
}

// publish sends a message and requires an answer with this status and without the
// invitation to send the same request again.
func (f *fanOut) publish(t *testing.T, status int, fields map[string]any) apiResult {
	t.Helper()
	r := f.send(t, http.MethodPost, writeRequest{publishPath(fanTopic), "admin", message(fields)})
	if r.Code != status || r.Header().Get(fwdRetryAfter) != "" {
		t.Fatalf("publish: %d %v %s, want %d", r.Code, r.Header(), r.Body.String(), status)
	}
	out := apiResult{status: r.Code, raw: r.Body.String()}
	if err := json.Unmarshal(r.Body.Bytes(), &out.body); err != nil {
		t.Fatal(err)
	}
	return out
}

// stored returns which subscriptions have a message, and since when.
func (f *fanOut) stored(t *testing.T, id string) map[string]time.Time {
	t.Helper()
	since := map[string]time.Time{}
	for _, name := range f.names {
		task, err := f.tasks.Get(t.Context(), id+":"+name)
		switch {
		case err == nil:
			since[name] = task.CreatedAt
		case !errors.Is(err, domain.ErrTaskNotFound):
			t.Fatal(err)
		}
	}
	return since
}

// One of three shards fails while a message is stored. The publisher hears that some
// subscriptions may be without it, and under which ID to publish it again. Once the
// shard works, the repeat gives the message to those that do not have it.
func TestPublishThatStopsHalfWay(t *testing.T) {
	names := make([]string, 40) // so many that every shard gets a task of every message
	for i := range names {
		names[i] = fmt.Sprintf("receiver-%02d", i)
	}
	f := newFanOut(t, 3, names...)
	broken := f.groups[2]

	broken.err = &raft.ApplyError{Code: domain.ErrLeaderUnavailable, Cause: errors.New("the queue of the log is full")}
	failed := f.publish(t, http.StatusServiceUnavailable, nil)
	id, _ := failed.body[keyMessageID].(string)
	if _, err := uuid.Parse(id); err != nil || failed.body[keyError] != codeIncomplete {
		t.Fatalf("the publisher does not hear that its message is incomplete, or which one it is: %s", failed.raw)
	}
	some := f.stored(t, id)
	if len(some) == 0 || len(some) == len(names) {
		t.Fatalf("%d of %d subscriptions have the message", len(some), len(names))
	}
	repeat := map[string]any{keyMessageID: id}
	if again := f.publish(t, http.StatusServiceUnavailable, repeat); again.body[keyError] != codeIncomplete || !maps.Equal(f.stored(t, id), some) {
		t.Fatalf("a repeat while the shard still fails: %s", again.raw)
	}

	broken.err = nil
	for range 2 {
		if done := f.publish(t, http.StatusAccepted, repeat); done.raw != published(id, names...) {
			t.Fatalf("the repeat: %s, want %s", done.raw, published(id, names...))
		}
	}
	all := f.stored(t, id)
	for name, since := range some {
		if !all[name].Equal(since) {
			t.Errorf("%s got the message a second time", name)
		}
	}
	for _, name := range names {
		stats, err := f.tasks.QueueStats(t.Context(), domain.Command(fanTopic+":"+name), fanOutTenant)
		if err != nil || stats.Ready != 1 {
			t.Errorf("the queue of %s has %+v, %v; want one task", name, stats, err)
		}
	}
}
