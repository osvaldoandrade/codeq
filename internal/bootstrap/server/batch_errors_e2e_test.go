package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The batch routes, against the section "Batches" of docs/errors.md.

const (
	keyMessage   = "message"
	pathResults  = pathTasks + "/batch/results"
	batchCreates = "POST " + pathTasksBatch
	batchResults = "POST " + pathResults
)

// expectOwnAnswers sends the refused requests alone, and then as items of
// batches: each in one of its own, all of them in one, and all of them before
// one that is taken. An item gets what the same request gets alone, and never
// answers for the batch.
func (s *bindingSuite) expectOwnAnswers(path, list string, refused []refusal, taken map[string]any) {
	s.t.Helper()
	items, want := make([]any, len(refused)), make([]map[string]any, len(refused))
	for i, r := range refused {
		alone := s.call(http.MethodPost, r.path, r.token, r.body)
		s.expect(alone, apierror.Status(r.code.Code), r.code.Code, r.name+", alone")
		items[i], want[i] = r.body, alone.body
	}
	send := func(label string, items []any, want []map[string]any) []any {
		s.t.Helper()
		r := s.call(http.MethodPost, path, refused[0].token, map[string]any{list: items})
		answers, _ := r.body[keyResults].([]any)
		if r.status != http.StatusOK || len(answers) != len(items) {
			s.t.Errorf("%s: %d %s, want 200 with an answer for each of the %d items", label, r.status, r.raw, len(items))
			return nil
		}
		for i := range want {
			got, _ := answers[i].(map[string]any)
			if got[keyError] != want[i][keyError] || got[keyMessage] != want[i][keyMessage] || got[keyResult] != nil || got[keyTask] != nil {
				s.t.Errorf("%s: item %d is answered with %v, want %v", label, i, got, want[i])
			}
		}
		return answers
	}
	for i, r := range refused {
		send(r.name+", in a batch of its own", items[i:i+1], want[i:i+1])
	}
	send("all of them", items, want)
	if answers := send("before one that is taken", append(items, taken), want); answers != nil {
		if last, _ := answers[len(want)].(map[string]any); last[keyError] != nil {
			s.t.Errorf("the item after the refused ones is answered with %v, want it taken", last)
		}
	}
}

func TestARefusedItemOfABatchIsAnsweredForItself(t *testing.T) {
	t.Run("results", func(t *testing.T) {
		s := newBindingSuite(t)
		s.checked.Allow("contentBase64")
		tasks := s.contractTasks()
		const command = "batched"
		done := s.createTask(staticProducerTok, command)
		s.claimAll(command, 1)
		elsewhere := s.createTask(staticProducerTok, command)
		s.expect(s.call(http.MethodPost, pathClaim, s.workerToken("local-tenant", "another-worker"), map[string]any{keyCommands: []string{command}}), http.StatusOK, "", "claim as another worker")

		result := func(id, status string, more ...string) map[string]any {
			body := map[string]any{fwdTaskID: id, keyStatus: status}
			for i := 0; i+1 < len(more); i += 2 {
				body[more[i]] = json.RawMessage(more[i+1])
			}
			return body
		}
		of := func(name string, body map[string]any, code *domain.Error) refusal {
			id, _ := body[fwdTaskID].(string)
			return refusal{name: name, path: pathTasks + "/" + id + "/result", token: staticWorkerTok, body: body, code: code}
		}
		s.expectOwnAnswers(pathResults, keyResults, []refusal{
			of("cancel nobody has asked for", result(tasks.held, statusCancelled), domain.ErrCancelNotRequested),
			of("unknown task", result("no-such-task", statusCompleted), domain.ErrTaskNotFound),
			of("task of another tenant", result(tasks.foreign, statusCompleted), domain.ErrTaskNotFound),
			of("task nobody holds", result(tasks.pending, statusCompleted), domain.ErrTaskNotInProgress),
			of("finished task", result(tasks.finished, statusCompleted), domain.ErrTaskNotInProgress),
			of("task another worker holds", result(elsewhere, statusCompleted), domain.ErrNotLeaseOwner),
			of("failure without an error", result(tasks.held, statusFailed), domain.ErrInvalidRequest),
			of("unknown status", result(tasks.held, "DONE"), domain.ErrInvalidRequest),
			of("number no client can read", result(tasks.held, statusCompleted, keyResult, `{"n":1e999}`), domain.ErrInvalidRequest),
			of("artifact with a content", result(tasks.held, statusCompleted, "artifacts", `[{"name":"a","contentBase64":"eA=="}]`), domain.ErrInvalidRequest),
			of("artifact with a content, for an unknown task", result("no-such-task", statusCompleted, "artifacts", `[{"name":"a","contentBase64":"eA=="}]`), domain.ErrInvalidRequest),
		}, result(done, statusCompleted))
		s.expectTaskStatus(done, statusCompleted)
		s.expectTaskStatus(tasks.held, statusInProgress)
		s.expectTaskStatus(elsewhere, statusInProgress)

		nameless := s.call(http.MethodPost, pathResults, staticWorkerTok, map[string]any{keyResults: []any{map[string]any{keyStatus: statusCompleted}}})
		if nameless.status != http.StatusOK || !strings.Contains(nameless.raw, domain.ErrTaskNotFound.Code) {
			t.Errorf("a result that names no task: %d %s, want 200 with task_not_found for the item", nameless.status, nameless.raw)
		}
	})

	t.Run("creates", func(t *testing.T) {
		s := newBindingSuite(t)
		tasks := s.contractTasks()
		create := func(more ...any) map[string]any {
			body := map[string]any{keyCommand: "batched", keyPayload: 1}
			for i := 0; i+1 < len(more); i += 2 {
				body[more[i].(string)] = more[i+1]
			}
			return body
		}
		of := func(name string, body map[string]any, code *domain.Error) refusal {
			return refusal{name: name, path: pathTasks, token: staticProducerTok, body: body, code: code}
		}
		s.expectOwnAnswers(pathTasksBatch, keyTasks, []refusal{
			of("command with a slash", create(keyCommand, "a/b"), domain.ErrInvalidRequest),
			of("malformed runAt", create("runAt", "soon"), domain.ErrInvalidRequest),
			of("malformed webhook", create("webhook", "ftp://example.com"), domain.ErrInvalidRequest),
			of("two identities", create(fwdTaskID, "one", "idempotencyKey", "two"), domain.ErrInvalidRequest),
			of("deadline without the policy", create("expiresAt", "2999-01-01T00:00:00Z"), domain.ErrInvalidRequest),
			of("task ID of another tenant", create(fwdTaskID, tasks.foreign), domain.ErrTaskIDConflict),
		}, create())
	})
}

// TestTheLeaderGetsABatchWithARefusedItem: a node that stopped leading refuses a
// batch as a whole, which sends it to the new leader, unless something of it is
// stored or may be. An item that is refused for itself changes nothing about that.
func TestTheLeaderGetsABatchWithARefusedItem(t *testing.T) {
	app := newReplicatedApp(t)
	const good, bad = "c", "a/b"
	create := func(command string) any { return map[string]any{keyCommand: command, keyPayload: 1} }
	// A create whose task an earlier one of the batch makes waits for the commit of
	// that one, and the creates after it have another commit.
	named := func(id string) any { return map[string]any{keyCommand: good, keyPayload: 1, fwdTaskID: id} }
	result := app.writes[batchResults].body.(map[string]any)[keyResults].([]any)[0]
	refused := map[string]any{fwdTaskID: result.(map[string]any)[fwdTaskID], keyStatus: statusCancelled}
	noLeader := &raft.ApplyError{Code: domain.ErrLeaderUnavailable, Cause: raft.ErrNotLeader}
	unknown := &raft.ApplyError{Code: domain.ErrOutcomeUnknown, Cause: raft.ErrNotLeader}

	for _, tc := range []struct {
		name  string
		route string
		list  string
		items []any
		raft  failingRaft
		want  string // the code of the batch, or the codes of its items
	}{
		{"a create refused, then no leader", batchCreates, keyTasks, []any{create(bad), create(good), create(good)}, failingRaft{err: noLeader}, "leader_unavailable"},
		{"no leader, then a create refused", batchCreates, keyTasks, []any{create(good), create(bad)}, failingRaft{err: noLeader}, "leader_unavailable"},
		{"creates that are stored", batchCreates, keyTasks, []any{create(good), create(bad), create(good)}, failingRaft{store: app.store, takes: 1}, "[ invalid_request ]"},
		{"creates with an unknown outcome", batchCreates, keyTasks, []any{create(good), create(bad), create(good)}, failingRaft{err: unknown}, "[outcome_unknown invalid_request outcome_unknown]"},
		{"creates that failed", batchCreates, keyTasks, []any{create(good), create(good)}, failingRaft{err: errors.New("input/output error")}, "[internal internal]"},
		{"a create stored, then no leader", batchCreates, keyTasks, []any{named("one"), create(bad), named("one"), create(good)}, failingRaft{err: noLeader, store: app.store, takes: 1}, "[ invalid_request  leader_unavailable]"},
		{"a create with an unknown outcome, then no leader", batchCreates, keyTasks, []any{named("two"), create(bad), named("two"), create(good)}, failingRaft{err: unknown}, "[outcome_unknown invalid_request leader_unavailable leader_unavailable]"},
		{"a create that failed, then no leader", batchCreates, keyTasks, []any{named("three"), named("three")}, failingRaft{err: errors.New("input/output error")}, "[internal leader_unavailable]"},
		{"a result refused, then no leader", batchResults, keyResults, []any{refused, result}, failingRaft{err: noLeader}, "leader_unavailable"},
		{"no leader, then a result refused", batchResults, keyResults, []any{result, refused}, failingRaft{err: noLeader}, "leader_unavailable"},
		{"a result refused, then an unknown outcome", batchResults, keyResults, []any{refused, result}, failingRaft{err: unknown}, "outcome_unknown"},
	} {
		*app.raft = tc.raft
		rec := app.send(t, http.MethodPost, writeRequest{app.writes[tc.route].path, app.writes[tc.route].token, map[string]any{tc.list: tc.items}})
		var body struct {
			Error   string
			Results []struct{ Error string }
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		got, status := body.Error, apierror.Status(body.Error)
		if got == "" {
			codes := make([]string, len(body.Results))
			for i, item := range body.Results {
				codes[i] = item.Error
			}
			got, status = fmt.Sprint(codes), http.StatusOK
		}
		if got != tc.want || rec.Code != status {
			t.Errorf("%s: %d %s; want %s", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

// TestABatchClaimThatFailsAnswersWithWhatItClaimed: every shard gives its tasks with one
// write. When the write of another shard fails, these tasks are leased to the caller, so
// it gets them together with the reason there are not more.
func TestABatchClaimThatFailsAnswersWithWhatItClaimed(t *testing.T) {
	const command, tenant, worker = "split", "tenant-a", "worker-1"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dbs, shards := make([]*pebblestore.DB, 2), make([]*pebblestore.TaskRepository, 2)
	for i := range shards {
		db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
		must(err)
		t.Cleanup(func() { _ = db.Close() })
		shards[i], err = pebblestore.OpenTaskRepository(db, time.UTC, "fixed", 1, 5)
		must(err)
		dbs[i] = db
	}
	tasks, err := pebblestore.NewShardedTaskRepository(shards)
	must(err)
	discard := slog.New(slog.DiscardHandler)
	app := &Application{
		Config:    &config.Config{},
		Engine:    (&pebbleRuntime{cfg: &config.Config{}, logger: discard}).httpEngine(),
		Scheduler: services.NewSchedulerService(tasks, nil, time.UTC, time.Now, 60, 50, 1, "fixed", 1, 900),
		Logger:    discard,
		WorkerValidator: claimsByToken{worker: {
			Subject: worker, EventTypes: []string{"*"}, Scopes: []string{"codeq:claim"}, Raw: map[string]any{"tenantId": tenant},
		}},
	}
	SetupMappings(app)
	// "a" and "c" belong to the first shard, "b" and "d" to the second.
	for _, id := range []string{"a", "b", "c", "d"} {
		_, err := app.Scheduler.CreateTask(t.Context(), command, `{}`, 0, "", 1, "", "", id, time.Time{}, 0, tenant)
		must(err)
	}
	// The shards take turns in being the first that is asked, and the second one begins.
	lost := &raft.ApplyError{Code: domain.ErrOutcomeUnknown, Cause: errors.New("leadership lost while committing log")}
	for i, takes := range []int{0, 1} {
		dbs[i].AttachReplicator(&failingRaft{store: dbs[i].Raw(), takes: takes, err: lost})
	}

	claim := writeRequest{pathClaim + "/batch", worker, map[string]any{keyCommands: []string{command}, "count": 4}}
	rec := (&replicatedApp{engine: app.Engine}).send(t, http.MethodPost, claim)
	var got struct {
		Tasks          []domain.Task
		Error, Message string
	}
	must(json.Unmarshal(rec.Body.Bytes(), &got))
	ids := make([]string, len(got.Tasks))
	for i, task := range got.Tasks {
		ids[i] = task.ID
	}
	if rec.Code != http.StatusOK || !slices.Equal(ids, []string{"b", "d"}) || got.Error != domain.ErrOutcomeUnknown.Code || got.Message == "" {
		t.Fatalf("a claim of four whose second shard fails: %d %s; want 200 with b, d and outcome_unknown", rec.Code, rec.Body.String())
	}
}
