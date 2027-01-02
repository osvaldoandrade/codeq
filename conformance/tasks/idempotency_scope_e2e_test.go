package tasks

import (
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
)

const (
	idemOtherTenant = "othertenant"
	idemLocalTenant = "local-tenant"
	idemKey         = "order-42"
	idemTopicB      = "order-notify"
	keyOrder        = "order"
)

func createWithKey(s *suite.Suite, token, command, key string, payload any) suite.ApiResult {
	s.T.Helper()
	return s.Call(http.MethodPost, "/v1/codeq/tasks", token, map[string]any{"command": command, "payload": payload, "idempotencyKey": key})
}

// expectOwnTask asserts that a create with a key another tenant already used
// was accepted as a create of the caller's own tenant: a new task, never the
// other tenant's.
func expectOwnTask(s *suite.Suite, r suite.ApiResult, tenant, foreignID, label string) string {
	s.T.Helper()
	s.Expect(r, http.StatusAccepted, "", label)
	id, _ := r.Body["id"].(string)
	if id == "" || id == foreignID || r.Body["tenantId"] != tenant {
		s.T.Fatalf("%s: %s; want a new task of %s, not %s", label, r.Raw, tenant, foreignID)
	}
	return id
}

func TestIdempotencyScopeE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	t.Run("tenant scope", func(t *testing.T) { s.T = t; idempotencyTenantScope(s) })
	t.Run("binding namespaces", func(t *testing.T) { s.T = t; idempotencyBindingNamespaces(s) })
	t.Run("batch", func(t *testing.T) { s.T = t; idempotencyBatch(s) })
	t.Run("producer stream", func(t *testing.T) { s.T = t; idempotencyProducerStream(s) })
	t.Run("concurrency keys", func(t *testing.T) { s.T = t; idempotencyWithConcurrencyKeys(s) })
}

func idempotencyTenantScope(s *suite.Suite) {
	secret := map[string]any{keyOrder: "secret-local"}
	first := createWithKey(s, suite.StaticProducer, "orders", idemKey, secret)
	s.Expect(first, http.StatusAccepted, "", "static local-tenant create")
	localID, _ := first.Body["id"].(string)

	// A Publish binding token of another tenant with the same key. Its key
	// is namespaced, so it can only create its own task.
	probe := createWithKey(s, s.BindingToken("Publish", idemOtherTenant, "orders", "pod-probe", nil), "orders", idemKey, 1)
	expectOwnTask(s, probe, idemOtherTenant, localID, "binding other tenant")

	// Another tenant with the same key, whatever its token kind and command:
	// the key is its own, so it creates its own task and replays that one.
	otherID := expectOwnTask(s, createWithKey(s, s.AdminToken(idemOtherTenant), "orders", idemKey, 1), idemOtherTenant, localID, "another tenant, same key")
	if otherID == probe.Body["id"] {
		s.T.Fatalf("a tenant key met the binding namespace of its tenant: %s", otherID)
	}
	replay := createWithKey(s, s.AdminToken(idemOtherTenant), "orders", idemKey, 2)
	s.Expect(replay, http.StatusAccepted, "", "another tenant, replay")
	if replay.Body["id"] != otherID {
		s.T.Fatalf("the other tenant's replay returned %v, want its own %s", replay.Body["id"], otherID)
	}
	expectOwnTask(s, createWithKey(s, s.AdminToken("acme"), "other-command", idemKey, 1), "acme", localID, "a third tenant, another command")

	// Same tenant: the idempotent replay is unchanged.
	again := createWithKey(s, suite.StaticProducer, "orders", idemKey, map[string]any{keyOrder: "changed"})
	s.Expect(again, http.StatusAccepted, "", "same-tenant replay")
	if again.Body["id"] != localID {
		s.T.Fatalf("same-tenant replay returned %v, want %s", again.Body["id"], localID)
	}
	replayAdmin := createWithKey(s, s.AdminToken(idemLocalTenant), "orders", idemKey, 2)
	s.Expect(replayAdmin, http.StatusAccepted, "", "same-tenant replay by another token kind")
	if replayAdmin.Body["id"] != localID {
		s.T.Fatalf("same-tenant admin replay returned %v, want %s", replayAdmin.Body["id"], localID)
	}

	// A NUL in a client key could write a component of a stored key: refused
	// for every token kind.
	forged := createWithKey(s, suite.StaticProducer, "orders", "acme"+"\x00"+"orders"+"\x00"+idemKey, 1)
	s.Expect(forged, http.StatusBadRequest, "invalid_request", "NUL in key")
	forged = createWithKey(s, s.AdminToken(idemOtherTenant), "orders", idemLocalTenant+"\x00"+idemKey, 1)
	s.Expect(forged, http.StatusBadRequest, "invalid_request", "another tenant's stored key as a client key")
}

func idempotencyBindingNamespaces(s *suite.Suite) {
	topicA := s.BindingToken("Publish", "acme", "orders", "pod-a", nil)
	topicASibling := s.BindingToken("Publish", "acme", "orders", "pod-a2", nil)
	topicB := s.BindingToken("Publish", "acme", idemTopicB, "pod-b", nil)
	const key = "shared-key"

	a1 := createWithKey(s, topicA, "orders", key, 1)
	s.Expect(a1, http.StatusAccepted, "", "topic A create")
	a2 := createWithKey(s, topicASibling, "orders", key, 2)
	s.Expect(a2, http.StatusAccepted, "", "topic A replay by another Pod")
	if a1.Body["id"] != a2.Body["id"] {
		s.T.Fatalf("binding replay within one topic created a new task: %v vs %v", a1.Body["id"], a2.Body["id"])
	}
	b := createWithKey(s, topicB, idemTopicB, key, 3)
	s.Expect(b, http.StatusAccepted, "", "topic B same key")
	if b.Body["id"] == a1.Body["id"] || b.Body["command"] != idemTopicB {
		s.T.Fatalf("two topics of one tenant collided: %s", b.Raw)
	}
	unbound := createWithKey(s, s.AdminToken("acme"), "orders", key, 4)
	s.Expect(unbound, http.StatusAccepted, "", "the same key of a token for the whole tenant")
	if unbound.Body["id"] == a1.Body["id"] {
		s.T.Fatalf("a key of the tenant met the one of a binding: %s", unbound.Raw)
	}
}

func idempotencyBatch(s *suite.Suite) {
	const taken, fresh = "batch-taken", "batch-fresh"
	s.Expect(createWithKey(s, suite.StaticProducer, "orders", taken, map[string]any{keyOrder: "secret-batch"}), http.StatusAccepted, "", "seed")
	item := func(key string) map[string]any {
		return map[string]any{"command": "orders", "payload": 1, "idempotencyKey": key}
	}
	seed := createWithKey(s, suite.StaticProducer, "orders", taken, 1)
	seedID, _ := seed.Body["id"].(string)
	// Another tenant's batch: both keys are its own, the one the first
	// tenant used included, and each item creates a task of its tenant.
	batch := map[string]any{"tasks": []any{item(taken), item(fresh)}}
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", s.AdminToken(idemOtherTenant), batch)
	s.Expect(r, http.StatusOK, "", "another tenant's batch")
	results, _ := r.Body["results"].([]any)
	if len(results) != 2 {
		s.T.Fatalf("batch results: %s", r.Raw)
	}
	ids := make([]any, len(results))
	for i, raw := range results {
		res, _ := raw.(map[string]any)
		task, _ := res["task"].(map[string]any)
		if res["error"] != nil || task == nil || task["tenantId"] != idemOtherTenant || task["id"] == seedID {
			s.T.Fatalf("batch item %d is not a new task of its own tenant: %v", i, res)
		}
		ids[i] = task["id"]
	}
	// The same batch again replays the tenant's own two tasks.
	r = s.Call(http.MethodPost, "/v1/codeq/tasks/batch", s.AdminToken(idemOtherTenant), batch)
	s.Expect(r, http.StatusOK, "", "another tenant's batch, replayed")
	results, _ = r.Body["results"].([]any)
	for i, raw := range results {
		task, _ := raw.(map[string]any)["task"].(map[string]any)
		if task == nil || task["id"] != ids[i] {
			s.T.Fatalf("batch replay item %d: %v, want task %v", i, raw, ids[i])
		}
	}

	publish := s.BindingToken("Publish", "acme", "orders", "pod-batch", nil)
	r = s.Call(http.MethodPost, "/v1/codeq/tasks/batch", publish, map[string]any{"tasks": []any{item(taken), item(taken)}})
	s.Expect(r, http.StatusOK, "", "binding batch")
	results, _ = r.Body["results"].([]any)
	if len(results) != 2 {
		s.T.Fatalf("binding batch results: %s", r.Raw)
	}
	first, _ := results[0].(map[string]any)["task"].(map[string]any)
	second, _ := results[1].(map[string]any)["task"].(map[string]any)
	if first == nil || second == nil || first["id"] != second["id"] || first["tenantId"] != "acme" {
		s.T.Fatalf("binding batch replay not namespaced and idempotent: %s", r.Raw)
	}
}

// streamCreate opens a producer stream with token and sends one create of
// bindingTopic under the idempotency key.
func streamCreate(s *suite.Suite, token, key string) *producerv1.CreateAck {
	s.T.Helper()
	return s.StreamCreateTask(token, &producerv1.CreateTask{Seq: 1, Command: "orders", Payload: []byte(`1`), IdempotencyKey: key})
}

func idempotencyProducerStream(s *suite.Suite) {
	const key = "stream-key"
	seed := createWithKey(s, suite.StaticProducer, "orders", key, map[string]any{keyOrder: "secret-stream"})
	s.Expect(seed, http.StatusAccepted, "", "seed")
	if ack := streamCreate(s, suite.StaticProducer, key); !ack.Ok || ack.TaskId != seed.Body["id"] {
		s.T.Fatalf("same-tenant stream replay: %v, want %v", ack, seed.Body["id"])
	}
	// Another tenant's stream with the same key creates and replays its own
	// task: the key is scoped by the tenant of the session.
	other := streamCreate(s, s.AdminToken(idemOtherTenant), key)
	if !other.Ok || other.TaskId == "" || other.TaskId == seed.Body["id"] {
		s.T.Fatalf("another tenant's stream create: %v, want a task of its own", other)
	}
	if again := streamCreate(s, s.AdminToken(idemOtherTenant), key); !again.Ok || again.TaskId != other.TaskId {
		s.T.Fatalf("another tenant's stream replay: %v, want %s", again, other.TaskId)
	}
	owned := s.Call(http.MethodGet, "/v1/codeq/tasks/"+other.TaskId, s.AdminToken(idemOtherTenant), nil)
	s.Expect(owned, http.StatusOK, "", "the stream task of the other tenant")
	if owned.Body["tenantId"] != idemOtherTenant {
		s.T.Fatalf("the stream created %s", owned.Raw)
	}
	// A key created on the stream replays over HTTP for the same tenant.
	viaHTTP := createWithKey(s, s.AdminToken(idemOtherTenant), "orders", key, 1)
	s.Expect(viaHTTP, http.StatusAccepted, "", "HTTP replay of a stream key")
	if viaHTTP.Body["id"] != other.TaskId {
		s.T.Fatalf("HTTP replay of a stream key returned %v, want %s", viaHTTP.Body["id"], other.TaskId)
	}
	if ack := streamCreate(s, suite.StaticProducer, "a\x00b"); ack.Ok || ack.GetRefusal().GetCode() != "invalid_request" {
		s.T.Fatalf("NUL key on stream: %v", ack)
	}
}

// idempotencyWithConcurrencyKeys: an idempotency key counts within the concurrency
// key of its create, and the two transports agree on it.
func idempotencyWithConcurrencyKeys(s *suite.Suite) {
	const key = "keyed-order"
	s.Node.Allow("concurrencyKey") // the server reads an empty one as none
	create := func(concurrencyKey string) string {
		s.T.Helper()
		r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{"command": "orders", "payload": 1, "idempotencyKey": key, "concurrencyKey": concurrencyKey})
		s.Expect(r, http.StatusAccepted, "", "create with the concurrency key "+concurrencyKey)
		id, _ := r.Body["id"].(string)
		return id
	}
	tasks := map[string]string{"": create(""), "a": create("a"), "b": create("b")}
	if tasks[""] == tasks["a"] || tasks["a"] == tasks["b"] || tasks["b"] == tasks[""] {
		s.T.Fatalf("one task for several concurrency keys: %v", tasks)
	}
	for concurrencyKey, want := range tasks {
		if again := create(concurrencyKey); again != want {
			s.T.Fatalf("replay with the concurrency key %q returned %s, want %s", concurrencyKey, again, want)
		}
		ack := s.StreamCreateTask(suite.StaticProducer, &producerv1.CreateTask{Seq: 1, Command: "orders", Payload: []byte(`1`), IdempotencyKey: key, ConcurrencyKey: concurrencyKey})
		if !ack.Ok || ack.TaskId != want {
			s.T.Fatalf("replay on the stream with the concurrency key %q: %v, want %s", concurrencyKey, ack, want)
		}
	}
}
