package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// v0.9.0 has no subscriptions of workers (ADR 0025). A worker of v0.8.0 may
// still ask for one, with the token it had then.

// scopeOfSubscriptions opened the routes up to v0.8.0.
const scopeOfSubscriptions = "codeq:subscribe"

// TestTheSubscriptionRoutesAreGone: they answer like any path that the API does
// not have, whoever asks.
func TestTheSubscriptionRoutesAreGone(t *testing.T) {
	s := newBindingSuite(t)
	for who, token := range map[string]string{
		"nobody":                 "",
		"a producer":             staticProducerTok,
		"a worker":               staticWorkerTok,
		"a worker with a grant":  s.workerToken(isoTenantA, "worker-1", "render"),
		"a binding-scoped token": s.bindingToken(policySubscribe, tenantConveste, bindingTopic, "pod-1", nil),
	} {
		for path, body := range map[string]map[string]any{
			"/v1/codeq/workers/subscriptions":                                                {"callbackUrl": "https://worker-7.example.com/ready"},
			"/v1/codeq/workers/subscriptions/0b0f7f0e-9d2f-4f0e-8f55-0d1a7c1f7a55/heartbeat": {},
		} {
			s.expect(s.call(http.MethodPost, path, token, body), http.StatusNotFound, domain.ErrNotFound.Code, who+" on "+path)
		}
	}
}

// TestATokenMayKeepTheScopeOfSubscriptions: tokens outlive an upgrade, so one
// with the scope works as it does without it, over HTTP and on the stream. The
// scope alone makes no worker of the token of a producer.
func TestATokenMayKeepTheScopeOfSubscriptions(t *testing.T) {
	const command = "old-scope"
	s := newBindingSuite(t)
	key := s.scopedToken(isoTenantA, append(strings.Fields(isoWorkerScopes), scopeOfSubscriptions), []string{command})
	id := s.createTask(key, command)
	claimed := s.call(http.MethodPost, pathClaim, key, map[string]any{keyCommands: []string{command}})
	s.expect(claimed, http.StatusOK, "", "claim")
	if claimed.body[keyID] != id {
		t.Fatalf("claimed %s, want task %s", claimed.raw, id)
	}
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/result", key, map[string]any{keyStatus: statusCompleted, keyResult: okResult}), http.StatusOK, "", "result")

	streamed := s.createTask(key, command)
	if task, err := s.streamClaim(key, command); err != nil || task.GetId() != streamed {
		t.Errorf("claim on the stream: %v, %v; want task %s", task, err, streamed)
	}

	alone := s.scopedToken(isoTenantA, []string{scopeOfSubscriptions}, []string{command})
	s.expect(s.call(http.MethodPost, pathClaim, alone, map[string]any{keyCommands: []string{command}}), http.StatusForbidden, domain.ErrForbidden.Code, "claim with the scope alone")
	if _, err := s.streamClaim(alone, command); status.Code(err) != codes.PermissionDenied {
		t.Errorf("claim on the stream with the scope alone: %v, want %s", err, codes.PermissionDenied)
	}
}

// subscriptionInV080 is what v0.8.0 stores for a worker that wants to be called
// at url when command has a task: the subscription, and its entry in the list of
// the command, by the time it ends.
func subscriptionInV080(command, url string) map[string]string {
	now := time.Now().UTC()
	ends := now.Add(time.Hour)
	body := `{"id":"s1","tenantId":"dev-tenant","callbackUrl":%q,"eventTypes":[%q],"deliveryMode":"fanout","minIntervalSeconds":5,"expiresAt":%q,"createdAt":%q}`
	entry := binary.BigEndian.AppendUint64([]byte("codeq/sub_event/"+command+"/"), uint64(ends.Unix()))
	return map[string]string{
		"codeq/sub/s1":        fmt.Sprintf(body, url, command, ends.Format(time.RFC3339), now.Format(time.RFC3339)),
		string(entry) + "/s1": "dev-tenant",
	}
}

// TestAStoredSubscriptionIsNotCalledAndGoes: the store of v0.8.0 can hold a
// subscription that has not ended, and so can a backup of it. Nobody is called
// for it any more. It stays as long as the cluster can still have a node of
// v0.8.0, and the first start after that removes it.
func TestAStoredSubscriptionIsNotCalledAndGoes(t *testing.T) {
	const command, shards = "render", 2
	worker, producer := newHookReceiver(t), newHookReceiver(t)
	stored := subscriptionInV080(command, worker.url)
	// held counts the records in the first store of a node that is stopped.
	held := func(n *versionNode) (records int) {
		t.Helper()
		editRaw(t, datadir.ShardPath(n.dir, shards, 0), func(db *pebbledb.DB) error {
			for key := range stored {
				_, value, err := db.Get([]byte(key))
				if errors.Is(err, pebbledb.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				records++
				if err := value.Close(); err != nil {
					return err
				}
			}
			return nil
		})
		return records
	}

	c := newVersionCluster(t)
	n, restored := c.nodes[0], c.nodes[1]
	withV080 := func(cfg *config.Config) {
		withoutRaft(shards)(cfg)
		cfg.Webhooks = localReceivers()
		pinAt(int(clusterversion.WorkerSubSweep.Since()) - 1)(cfg)
	}
	c.start(n, current, withV080)
	n.stop()
	editRaw(t, datadir.ShardPath(n.dir, shards, 0), func(db *pebbledb.DB) error {
		var err error
		for key, value := range stored {
			err = errors.Join(err, db.Set([]byte(key), []byte(value), pebbledb.Sync))
		}
		return err
	})
	c.start(n, current, withV080)
	client := newFinishedClient(t, n.server.URL)
	client.call(http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":%q,"payload":{},"taskId":"one","webhook":%q}`, command, producer.url), nil)
	client.claim("one", command, 60)
	client.end("one", "result", completedBody)
	wait.Until(t, wait.DefaultTimeout, "the callback with the result", func() bool { return producer.hits.Load() == 1 })
	if calls := worker.hits.Load(); calls != 0 {
		t.Errorf("the worker of the subscription was called %d times", calls)
	}

	restoreInto(t, restored, saveBackup(t, n))
	n.stop()
	for which, n := range map[string]*versionNode{"the upgraded node": n, "a node with the backup": restored} {
		if records := held(n); records != len(stored) {
			t.Fatalf("%s starts with %d records of the subscription, want %d", which, records, len(stored))
		}
		c.start(n, current, withoutRaft(shards))
		if task := newFinishedClient(t, n.server.URL).task("one"); task.Status != domain.StatusCompleted {
			t.Errorf("%s: the task is %s", which, task.Status)
		}
		n.stop()
		if records := held(n); records != 0 {
			t.Errorf("%s still has %d records of the subscription", which, records)
		}
	}
}
