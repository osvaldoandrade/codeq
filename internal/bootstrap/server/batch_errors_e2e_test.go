package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The batch routes, against the section "Batches" of docs/errors.md.

const (
	keyMessage   = "message"
	pathResults  = pathTasks + "/batch/results"
	batchCreates = "POST " + pathTasksBatch
	batchClaims  = "POST " + pathClaim + "/batch"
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
			of("artifact outside its result", result(tasks.held, statusCompleted, "artifacts", `[{"name":"../a","contentBase64":"eA=="}]`), domain.ErrInvalidRequest),
			of("artifact that does not decode", result(tasks.held, statusCompleted, "artifacts", `[{"name":"a","contentBase64":"?"}]`), domain.ErrInvalidRequest),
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
		{"a create stored, then no leader", batchCreates, keyTasks, []any{create(good), create(bad), create(good)}, failingRaft{err: noLeader, store: app.store, takes: 1}, "[ invalid_request leader_unavailable]"},
		{"a create with an unknown outcome, then no leader", batchCreates, keyTasks, []any{create(good), create(bad), create(good)}, failingRaft{err: unknown}, "[outcome_unknown invalid_request leader_unavailable]"},
		{"a create that failed, then no leader", batchCreates, keyTasks, []any{create(good), create(good)}, failingRaft{err: errors.New("input/output error")}, "[internal leader_unavailable]"},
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

// TestABatchClaimThatFailsAnswersWithWhatItClaimed: the tasks claimed before the
// failure are leased to the caller, so it gets them together with the reason
// there are not more.
func TestABatchClaimThatFailsAnswersWithWhatItClaimed(t *testing.T) {
	app := newReplicatedApp(t)
	*app.raft = failingRaft{store: app.store, takes: 2}
	if rec := app.send(t, http.MethodPost, app.writes[batchCreates]); rec.Code != http.StatusOK || app.raft.takes != 0 {
		t.Fatalf("create two tasks: %d %s", rec.Code, rec.Body.String())
	}
	claim := app.writes[batchClaims]
	claim.body.(map[string]any)["count"] = 3
	*app.raft = failingRaft{store: app.store, takes: 2, err: &raft.ApplyError{Code: domain.ErrLeaderUnavailable, Cause: raft.ErrNotLeader}}
	rec := app.send(t, http.MethodPost, claim)
	var got struct {
		Tasks          []domain.Task
		Error, Message string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || len(got.Tasks) != 2 || got.Error != domain.ErrLeaderUnavailable.Code || got.Message == "" {
		t.Fatalf("a claim of three whose third fails: %d %s; want 200 with two tasks and leader_unavailable", rec.Code, rec.Body.String())
	}
}
