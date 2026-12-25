package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The idempotency e2e suite runs the production router: an idempotency key
// is scoped by the tenant of the token (ADR 0018 rule 3), so it never returns
// another tenant's task and two tenants can use the same key, for any token
// kind; binding keys are also namespaced per event type.

const (
	idemOtherTenant = "othertenant"
	idemLocalTenant = "local-tenant"
	idemKey         = "order-42"
	idemTopicB      = "cflow-notificar"
	keyIdempotency  = "idempotencyKey"
	keyID           = "id"
	keyTenantID     = "tenantId"
	keyResults      = "results"
	keyTask         = "task"
	pathTasksBatch  = pathTasks + "/batch"
	keyOrder        = "order"
)

func (s *bindingSuite) createWithKey(token, command, key string, payload any) apiResult {
	s.t.Helper()
	return s.call(http.MethodPost, pathTasks, token, map[string]any{keyCommand: command, keyPayload: payload, keyIdempotency: key})
}

// expectOwnTask asserts that a create with a key another tenant already used
// was accepted as a create of the caller's own tenant: a new task, never the
// other tenant's.
func (s *bindingSuite) expectOwnTask(r apiResult, tenant, foreignID, label string) string {
	s.t.Helper()
	s.expect(r, http.StatusAccepted, "", label)
	id, _ := r.body[keyID].(string)
	if id == "" || id == foreignID || r.body[keyTenantID] != tenant {
		s.t.Fatalf("%s: %s; want a new task of %s, not %s", label, r.raw, tenant, foreignID)
	}
	return id
}

func TestIdempotencyScopeE2E(t *testing.T) {
	s := newBindingSuite(t)
	t.Run("tenant scope", func(t *testing.T) { s.t = t; s.idempotencyTenantScope() })
	t.Run("binding namespaces", func(t *testing.T) { s.t = t; s.idempotencyBindingNamespaces() })
	t.Run("batch", func(t *testing.T) { s.t = t; s.idempotencyBatch() })
	t.Run("producer stream", func(t *testing.T) { s.t = t; s.idempotencyProducerStream() })
	t.Run("concurrency keys", func(t *testing.T) { s.t = t; s.idempotencyWithConcurrencyKeys() })
}

func (s *bindingSuite) idempotencyTenantScope() {
	secret := map[string]any{keyOrder: "secret-local"}
	first := s.createWithKey(staticProducerTok, bindingTopic, idemKey, secret)
	s.expect(first, http.StatusAccepted, "", "static local-tenant create")
	localID, _ := first.body[keyID].(string)

	// A Publish binding token of another tenant with the same key. Its key
	// is namespaced, so it can only create its own task.
	probe := s.createWithKey(s.bindingToken(policyPublish, idemOtherTenant, bindingTopic, "pod-probe", nil), bindingTopic, idemKey, 1)
	s.expectOwnTask(probe, idemOtherTenant, localID, "binding other tenant")

	// Another tenant with the same key, whatever its token kind and command:
	// the key is its own, so it creates its own task and replays that one.
	otherID := s.expectOwnTask(s.createWithKey(s.adminToken(idemOtherTenant), bindingTopic, idemKey, 1), idemOtherTenant, localID, "another tenant, same key")
	if otherID == probe.body[keyID] {
		s.t.Fatalf("a tenant key met the binding namespace of its tenant: %s", otherID)
	}
	replay := s.createWithKey(s.adminToken(idemOtherTenant), bindingTopic, idemKey, 2)
	s.expect(replay, http.StatusAccepted, "", "another tenant, replay")
	if replay.body[keyID] != otherID {
		s.t.Fatalf("the other tenant's replay returned %v, want its own %s", replay.body[keyID], otherID)
	}
	s.expectOwnTask(s.createWithKey(s.adminToken(tenantConveste), "other-command", idemKey, 1), tenantConveste, localID, "a third tenant, another command")

	// Same tenant: the idempotent replay is unchanged.
	again := s.createWithKey(staticProducerTok, bindingTopic, idemKey, map[string]any{keyOrder: "changed"})
	s.expect(again, http.StatusAccepted, "", "same-tenant replay")
	if again.body[keyID] != localID {
		s.t.Fatalf("same-tenant replay returned %v, want %s", again.body[keyID], localID)
	}
	replayAdmin := s.createWithKey(s.adminToken(idemLocalTenant), bindingTopic, idemKey, 2)
	s.expect(replayAdmin, http.StatusAccepted, "", "same-tenant replay by another token kind")
	if replayAdmin.body[keyID] != localID {
		s.t.Fatalf("same-tenant admin replay returned %v, want %s", replayAdmin.body[keyID], localID)
	}

	// A NUL in a client key could write a component of a stored key: refused
	// for every token kind.
	forged := s.createWithKey(staticProducerTok, bindingTopic, tenantConveste+"\x00"+bindingTopic+"\x00"+idemKey, 1)
	s.expect(forged, http.StatusBadRequest, "invalid_request", "NUL in key")
	forged = s.createWithKey(s.adminToken(idemOtherTenant), bindingTopic, idemLocalTenant+"\x00"+idemKey, 1)
	s.expect(forged, http.StatusBadRequest, "invalid_request", "another tenant's stored key as a client key")
}

func (s *bindingSuite) idempotencyBindingNamespaces() {
	topicA := s.bindingToken(policyPublish, tenantConveste, bindingTopic, "pod-a", nil)
	topicASibling := s.bindingToken(policyPublish, tenantConveste, bindingTopic, "pod-a2", nil)
	topicB := s.bindingToken(policyPublish, tenantConveste, idemTopicB, "pod-b", nil)
	const key = "shared-key"

	a1 := s.createWithKey(topicA, bindingTopic, key, 1)
	s.expect(a1, http.StatusAccepted, "", "topic A create")
	a2 := s.createWithKey(topicASibling, bindingTopic, key, 2)
	s.expect(a2, http.StatusAccepted, "", "topic A replay by another Pod")
	if a1.body[keyID] != a2.body[keyID] {
		s.t.Fatalf("binding replay within one topic created a new task: %v vs %v", a1.body[keyID], a2.body[keyID])
	}
	b := s.createWithKey(topicB, idemTopicB, key, 3)
	s.expect(b, http.StatusAccepted, "", "topic B same key")
	if b.body[keyID] == a1.body[keyID] || b.body[keyCommand] != idemTopicB {
		s.t.Fatalf("two topics of one tenant collided: %s", b.raw)
	}
	legacy := s.createWithKey(s.adminToken(tenantConveste), bindingTopic, key, 4)
	s.expect(legacy, http.StatusAccepted, "", "legacy key of the same tenant")
	if legacy.body[keyID] == a1.body[keyID] {
		s.t.Fatalf("legacy key collided with a binding namespace: %s", legacy.raw)
	}
}

func (s *bindingSuite) idempotencyBatch() {
	const taken, fresh = "batch-taken", "batch-fresh"
	s.expect(s.createWithKey(staticProducerTok, bindingTopic, taken, map[string]any{keyOrder: "secret-batch"}), http.StatusAccepted, "", "seed")
	item := func(key string) map[string]any {
		return map[string]any{keyCommand: bindingTopic, keyPayload: 1, keyIdempotency: key}
	}
	seed := s.createWithKey(staticProducerTok, bindingTopic, taken, 1)
	seedID, _ := seed.body[keyID].(string)
	// Another tenant's batch: both keys are its own, the one the first
	// tenant used included, and each item creates a task of its tenant.
	batch := map[string]any{keyTasks: []any{item(taken), item(fresh)}}
	r := s.call(http.MethodPost, pathTasksBatch, s.adminToken(idemOtherTenant), batch)
	s.expect(r, http.StatusOK, "", "another tenant's batch")
	results, _ := r.body[keyResults].([]any)
	if len(results) != 2 {
		s.t.Fatalf("batch results: %s", r.raw)
	}
	ids := make([]any, len(results))
	for i, raw := range results {
		res, _ := raw.(map[string]any)
		task, _ := res[keyTask].(map[string]any)
		if res["error"] != nil || task == nil || task[keyTenantID] != idemOtherTenant || task[keyID] == seedID {
			s.t.Fatalf("batch item %d is not a new task of its own tenant: %v", i, res)
		}
		ids[i] = task[keyID]
	}
	// The same batch again replays the tenant's own two tasks.
	r = s.call(http.MethodPost, pathTasksBatch, s.adminToken(idemOtherTenant), batch)
	s.expect(r, http.StatusOK, "", "another tenant's batch, replayed")
	results, _ = r.body[keyResults].([]any)
	for i, raw := range results {
		task, _ := raw.(map[string]any)[keyTask].(map[string]any)
		if task == nil || task[keyID] != ids[i] {
			s.t.Fatalf("batch replay item %d: %v, want task %v", i, raw, ids[i])
		}
	}

	publish := s.bindingToken(policyPublish, tenantConveste, bindingTopic, "pod-batch", nil)
	r = s.call(http.MethodPost, pathTasksBatch, publish, map[string]any{keyTasks: []any{item(taken), item(taken)}})
	s.expect(r, http.StatusOK, "", "binding batch")
	results, _ = r.body[keyResults].([]any)
	if len(results) != 2 {
		s.t.Fatalf("binding batch results: %s", r.raw)
	}
	first, _ := results[0].(map[string]any)[keyTask].(map[string]any)
	second, _ := results[1].(map[string]any)[keyTask].(map[string]any)
	if first == nil || second == nil || first[keyID] != second[keyID] || first[keyTenantID] != tenantConveste {
		s.t.Fatalf("binding batch replay not namespaced and idempotent: %s", r.raw)
	}
}

// streamCreate opens a producer stream with token and sends one create of
// bindingTopic under the idempotency key.
func (s *bindingSuite) streamCreate(token, key string) *producerpb.CreateAck {
	s.t.Helper()
	return s.streamCreateTask(token, &producerpb.CreateTask{Seq: 1, Command: bindingTopic, Payload: []byte(`1`), IdempotencyKey: key})
}

// streamCreateTask opens a producer stream with token, sends create and
// returns its ack.
func (s *bindingSuite) streamCreateTask(token string, create *producerpb.CreateTask) *producerpb.CreateAck {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := producerpb.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatalf("producer stream: %v", err)
	}
	_ = stream.Send(&producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Hello{Hello: &producerpb.Hello{Token: token}}})
	if _, err := stream.Recv(); err != nil {
		s.t.Fatalf("producer hello: %v", err)
	}
	_ = stream.Send(&producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Create{Create: create}})
	ev, err := stream.Recv()
	if err != nil || ev.GetCreateAck() == nil {
		s.t.Fatalf("producer create ack: %v %v", ev, err)
	}
	return ev.GetCreateAck()
}

func (s *bindingSuite) idempotencyProducerStream() {
	const key = "stream-key"
	seed := s.createWithKey(staticProducerTok, bindingTopic, key, map[string]any{keyOrder: "secret-stream"})
	s.expect(seed, http.StatusAccepted, "", "seed")
	if ack := s.streamCreate(staticProducerTok, key); !ack.Ok || ack.TaskId != seed.body[keyID] {
		s.t.Fatalf("same-tenant stream replay: %v, want %v", ack, seed.body[keyID])
	}
	// Another tenant's stream with the same key creates and replays its own
	// task: the key is scoped by the tenant of the session.
	other := s.streamCreate(s.adminToken(idemOtherTenant), key)
	if !other.Ok || other.TaskId == "" || other.TaskId == seed.body[keyID] {
		s.t.Fatalf("another tenant's stream create: %v, want a task of its own", other)
	}
	if again := s.streamCreate(s.adminToken(idemOtherTenant), key); !again.Ok || again.TaskId != other.TaskId {
		s.t.Fatalf("another tenant's stream replay: %v, want %s", again, other.TaskId)
	}
	owned := s.call(http.MethodGet, pathTasks+"/"+other.TaskId, s.adminToken(idemOtherTenant), nil)
	s.expect(owned, http.StatusOK, "", "the stream task of the other tenant")
	if owned.body[keyTenantID] != idemOtherTenant {
		s.t.Fatalf("the stream created %s", owned.raw)
	}
	// A key created on the stream replays over HTTP for the same tenant.
	viaHTTP := s.createWithKey(s.adminToken(idemOtherTenant), bindingTopic, key, 1)
	s.expect(viaHTTP, http.StatusAccepted, "", "HTTP replay of a stream key")
	if viaHTTP.body[keyID] != other.TaskId {
		s.t.Fatalf("HTTP replay of a stream key returned %v, want %s", viaHTTP.body[keyID], other.TaskId)
	}
	if ack := s.streamCreate(staticProducerTok, "a\x00b"); ack.Ok || ack.Code != "invalid_request" {
		s.t.Fatalf("NUL key on stream: %v", ack)
	}
}

// idempotencyWithConcurrencyKeys: an idempotency key counts within the concurrency
// key of its create, and the two transports agree on it.
func (s *bindingSuite) idempotencyWithConcurrencyKeys() {
	const key = "keyed-order"
	s.checked.Allow(keyConcurrencyKey) // the server reads an empty one as none
	create := func(concurrencyKey string) string {
		s.t.Helper()
		r := s.call(http.MethodPost, pathTasks, staticProducerTok, map[string]any{keyCommand: bindingTopic, keyPayload: 1, keyIdempotency: key, keyConcurrencyKey: concurrencyKey})
		s.expect(r, http.StatusAccepted, "", "create with the concurrency key "+concurrencyKey)
		id, _ := r.body[keyID].(string)
		return id
	}
	tasks := map[string]string{"": create(""), "a": create("a"), "b": create("b")}
	if tasks[""] == tasks["a"] || tasks["a"] == tasks["b"] || tasks["b"] == tasks[""] {
		s.t.Fatalf("one task for several concurrency keys: %v", tasks)
	}
	for concurrencyKey, want := range tasks {
		if again := create(concurrencyKey); again != want {
			s.t.Fatalf("replay with the concurrency key %q returned %s, want %s", concurrencyKey, again, want)
		}
		ack := s.streamCreateTask(staticProducerTok, &producerpb.CreateTask{Seq: 1, Command: bindingTopic, Payload: []byte(`1`), IdempotencyKey: key, ConcurrencyKey: concurrencyKey})
		if !ack.Ok || ack.TaskId != want {
			s.t.Fatalf("replay on the stream with the concurrency key %q: %v, want %s", concurrencyKey, ack, want)
		}
	}
}

// seedMappingFromBeforeTheUpgrade writes, into the data directory the server
// is about to open, a task of tenant with an idempotency mapping in the form
// releases up to v0.5.15 stored: the client key alone. It returns the task ID.
func seedMappingFromBeforeTheUpgrade(t *testing.T, cfg *config.Config, clientKey, tenant string) string {
	t.Helper()
	var id string
	suiteData(t, cfg, func(_ *pebblestore.DB, repo *pebblestore.TaskRepository) {
		task, err := repo.Enqueue(context.Background(), bindingTopic, `{"from":"before the upgrade"}`, 0, "", 3, clientKey, "", "", time.Time{}, tenant)
		if err != nil {
			t.Fatalf("seed the task: %v", err)
		}
		id = task.ID
	})
	return id
}

// TestIdempotencyKeyFromBeforeTheUpgradeE2E starts the server on data that
// holds a key in the old, shared form. The tenant that created the task still
// replays it, on HTTP and on the stream; another tenant with the same key
// gets its own task (ADR 0018 rule 3, the release of dual reads).
func TestIdempotencyKeyFromBeforeTheUpgradeE2E(t *testing.T) {
	const clientKey = "order-before-the-upgrade"
	oldID := ""
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		oldID = seedMappingFromBeforeTheUpgrade(t, cfg, clientKey, isoTenantA)
	})
	owner, other := s.producerToken(isoTenantA), s.producerToken(isoTenantB)

	retry := s.createWithKey(owner, bindingTopic, clientKey, map[string]any{"retry": true})
	s.expect(retry, http.StatusAccepted, "", "the owner's retry")
	if retry.body[keyID] != oldID || retry.body[keyTenantID] != isoTenantA {
		t.Fatalf("the owner's retry returned %s; want the task %s created before the upgrade", retry.raw, oldID)
	}
	if ack := s.streamCreate(owner, clientKey); !ack.Ok || ack.TaskId != oldID {
		t.Fatalf("the owner's retry on the stream: %v, want %s", ack, oldID)
	}

	mine := s.expectOwnTask(s.createWithKey(other, bindingTopic, clientKey, 1), isoTenantB, oldID, "another tenant, same key")
	again := s.createWithKey(other, bindingTopic, clientKey, 2)
	s.expect(again, http.StatusAccepted, "", "another tenant, replay")
	if again.body[keyID] != mine {
		t.Fatalf("the other tenant's replay returned %v, want %s", again.body[keyID], mine)
	}
	if ack := s.streamCreate(other, clientKey); !ack.Ok || ack.TaskId != mine {
		t.Fatalf("the other tenant's replay on the stream: %v, want %s", ack, mine)
	}
	// The owner is not affected by the other tenant's task.
	retry = s.createWithKey(owner, bindingTopic, clientKey, 3)
	s.expect(retry, http.StatusAccepted, "", "the owner's second retry")
	if retry.body[keyID] != oldID {
		t.Fatalf("the owner's second retry returned %v, want %s", retry.body[keyID], oldID)
	}
}
