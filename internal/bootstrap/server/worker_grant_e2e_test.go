package server

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The rules about the command grant of a worker token, over HTTP and on the
// worker stream (ADR 0030): a token with eventTypes claims what the list allows,
// and one without the claim that names a worker scope claims every command that
// is not reserved.

const (
	// The two answers to a valid token that has no grant, on the worker routes
	// and at the end of a worker stream.
	saysNoCommands    = "the eventTypes of the token name no command"
	saysNoWorkerScope = "the token has no worker scope"
)

// forWorkers gives a token the audience of the workers, so that the worker
// validator is the one to accept it.
func forWorkers(claims map[string]any) { claims[claimAudience] = topicTestWorkerAudience }

// audiences are the two ways a token gets to the worker routes: accepted by the
// worker validator, or by the one of the producers.
var audiences = map[string]func(map[string]any){"a worker's audience": forWorkers, "a producer's audience": func(map[string]any) {}}

// expectNoWorker holds a token to the answer of a token that is no worker's, on
// every worker route there is and on the worker stream.
func (s *bindingSuite) expectNoWorker(ctx context.Context, token, says, label string) {
	s.t.Helper()
	asked := 0
	for _, row := range slices.Sorted(maps.Keys(routeScopes)) {
		if len(routeScopes[row]) == 0 || strings.Contains(row, adminPrefix) {
			continue
		}
		r := s.request(row, token)
		s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, label+", "+row)
		if r.body["message"] != says {
			s.t.Errorf("%s, %s: %s, want the message %q", label, row, r.raw, says)
		}
		asked++
	}
	if asked < 9 {
		s.t.Fatalf("%d worker routes were called, want at least 9", asked)
	}
	if _, _, err := s.streamAs(ctx, token, ""); status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != says {
		s.t.Errorf("%s on the stream: %v, want %s: %s", label, err, codes.PermissionDenied, says)
	}
}

// TestEventTypesThatNameNothingGrantNothing: a token whose eventTypes are an
// empty list, blank entries or no list at all is restricted to nothing. Its
// worker scopes do not make it a worker, as they do for a token without the
// claim.
func TestEventTypesThatNameNothingGrantNothing(t *testing.T) {
	const command = "blank-grant"
	s := newBindingSuite(t)
	scopes := strings.Fields(isoWorkerScopes)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for from, audience := range audiences {
		for name, eventTypes := range map[string]any{
			"an empty list":               []string{},
			"a blank entry":               []string{""},
			"blank entries":               []string{" ", "\t", ""},
			"a string in place of a list": command,
			"the wildcard as a string":    "*",
			"null":                        nil,
			"a number":                    7,
			"an object":                   map[string]any{command: true},
			"a list of numbers":           []int{1, 2},
			"a list inside a list":        [][]string{{command}},
		} {
			token := s.scopedToken(isoTenantA, scopes, nil, audience, func(claims map[string]any) { claims[claimEventTypes] = eventTypes })
			s.expectNoWorker(ctx, token, saysNoCommands, from+", "+name)
		}

		// Next to a command a blank entry is ignored.
		token := s.scopedToken(isoTenantA, scopes, []string{" ", command, ""}, audience)
		id := s.createTask(s.producerToken(isoTenantA), command)
		r := s.call(http.MethodPost, pathClaim, token, map[string]any{fwdLease: 60})
		if s.expect(r, http.StatusOK, "", from+", a command and blanks"); r.body[keyID] != id {
			t.Fatalf("%s: claimed %s, want task %s", from, r.raw, id)
		}
		id = s.createTask(s.producerToken(isoTenantA), command)
		if task, err := s.streamClaim(token, command); err != nil || task.GetId() != id {
			t.Fatalf("%s: claimed %v on the stream, %v; want task %s", from, task, err, id)
		}
	}
}

// TestAWorkerTokenWithoutAGrantReadsNothing: some routes take the tokens of producers
// and of workers. A worker token without a grant is neither, and hears what it lacks.
func TestAWorkerTokenWithoutAGrantReadsNothing(t *testing.T) {
	s := newBindingSuite(t)
	scopes := strings.Fields(isoWorkerScopes)
	for _, row := range []string{"GET /v1/codeq/tasks/:id", "GET /v1/codeq/tasks/:id/result", "GET /v1/codeq/raft/status"} {
		for says, token := range map[string]string{
			saysNoCommands:    s.scopedToken(isoTenantA, scopes, []string{}, forWorkers),
			saysNoWorkerScope: s.scopedToken(isoTenantA, []string{auth.ScopeAdmin}, nil, forWorkers),
		} {
			r := s.request(row, token)
			s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, row)
			if r.body["message"] != says {
				t.Errorf("%s: %s, want the message %q", row, r.raw, says)
			}
		}
		for who, token := range map[string]string{
			"a worker with a grant":            s.scopedToken(isoTenantA, scopes, []string{"*"}, forWorkers),
			"a worker by its scopes":           s.scopedToken(isoTenantA, scopes, nil, forWorkers),
			"a worker by one scope":            s.scopedToken(isoTenantA, []string{auth.ScopeHeartbeat}, nil, forWorkers),
			"a producer":                       s.scopedToken(isoTenantA, nil, nil),
			"a producer with an empty list":    s.scopedToken(isoTenantA, scopes, []string{}),
			"a producer that administers too":  s.scopedToken(isoTenantA, []string{auth.ScopeAdmin}, nil),
			"a producer that works by scopes":  s.scopedToken(isoTenantA, scopes, nil),
			"a producer of a reserved command": s.scopedToken(isoTenantA, nil, []string{"cf-logs"}),
		} {
			if r := s.request(row, token); !opened(r) {
				t.Errorf("%s, %s: %d %s", row, who, r.status, r.raw)
			}
		}
	}
}

// claimsFor are the ways to claim for commands, over HTTP and on the worker
// stream. Each returns the IDs of the tasks it got, or the message of the
// invalid_request that refused it.
func (s *bindingSuite) claimsFor(ctx context.Context, commands []string) map[string]func(token string) ([]string, string) {
	overHTTP := func(path string, body map[string]any) func(string) ([]string, string) {
		if commands != nil {
			body[keyCommands] = commands
		}
		return func(token string) ([]string, string) {
			s.t.Helper()
			r := s.call(http.MethodPost, path, token, body)
			if r.status != http.StatusOK {
				s.expect(r, http.StatusBadRequest, domain.ErrInvalidRequest.Code, path)
				message, _ := r.body["message"].(string)
				return nil, message
			}
			tasks, several := r.body[keyTasks].([]any)
			if !several {
				tasks = []any{r.body}
			}
			var ids []string
			for _, task := range tasks {
				fields, _ := task.(map[string]any)
				id, _ := fields[keyID].(string)
				ids = append(ids, id)
			}
			return ids, ""
		}
	}
	onTheStream := func(count int32) func(string) ([]string, string) {
		return func(token string) ([]string, string) {
			s.t.Helper()
			stream, _, err := s.streamAs(ctx, token, "")
			if err != nil {
				s.t.Fatal(err)
			}
			defer func() { _ = stream.CloseSend() }()
			ready := &workerv1.Ready{Commands: commands, Count: count}
			if err := stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: ready}}); err != nil {
				s.t.Fatal(err)
			}
			event, err := stream.Recv()
			if err != nil {
				s.t.Fatalf("a Ready for %d tasks: %v", count, err)
			}
			if refusal := event.GetReadyRefused().GetRefusal(); refusal != nil {
				if refusal.GetCode() != domain.ErrInvalidRequest.Code {
					s.t.Fatalf("a Ready for %d tasks: %v, want %s", count, refusal, domain.ErrInvalidRequest.Code)
				}
				return nil, refusal.GetMessage()
			}
			tasks := event.GetTaskBatch().GetTasks()
			if one := event.GetTask().GetTask(); one != nil {
				tasks = append(tasks, one)
			}
			var ids []string
			for _, task := range tasks {
				ids = append(ids, task.GetId())
			}
			return ids, ""
		}
	}
	return map[string]func(string) ([]string, string){
		"claim":          overHTTP(pathClaim, map[string]any{}),
		"batch claim":    overHTTP(pathClaim+"/batch", map[string]any{"count": 4}),
		"Ready":          onTheStream(0),
		"Ready for four": onTheStream(4),
	}
}

// eachNamelessClaim runs check for every way to claim without naming a command.
// Each has a tenant of its own, with one ready task of every command: ready has
// their IDs.
func (s *bindingSuite) eachNamelessClaim(ctx context.Context, t *testing.T, name string, commands []string, check func(tenant string, ready map[string]string, claim func(token string) ([]string, string))) {
	t.Helper()
	for what, none := range map[string][]string{"no commands": nil, "only blanks": {" ", ""}} {
		for how, claim := range s.claimsFor(ctx, none) {
			t.Run(name+", "+what+", "+how, func(t *testing.T) {
				s.t = t
				tenant := strings.NewReplacer(" ", "-", ",", "").Replace(strings.ToLower(name + " " + what + " " + how))
				ready := map[string]string{}
				for _, command := range commands {
					ready[command] = s.createTask(s.producerToken(tenant), command)
				}
				check(tenant, ready, claim)
			})
		}
	}
}

// TestAClaimWithoutCommands: it is for the commands that the grant lists, next
// to the wildcard or not. The wildcard alone names none: the claim is refused
// and leaves every task where it is.
func TestAClaimWithoutCommands(t *testing.T) {
	const listed = "listed"
	commands := []string{listed, "unlisted", "GENERATE_MASTER", "GENERATE_CREATIVE"}
	s := newBindingSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for name, grant := range map[string][]string{
		"a list":                 {listed},
		"a list and a blank":     {" ", listed},
		"the wildcard in a list": {listed, "*"},
	} {
		s.eachNamelessClaim(ctx, t, name, commands, func(tenant string, ready map[string]string, claim func(string) ([]string, string)) {
			ids, refusal := claim(s.workerToken(tenant, "worker", grant...))
			if refusal != "" || !slices.Equal(ids, []string{ready[listed]}) {
				s.t.Fatalf("got the tasks %q and the refusal %q, want the one of the listed command, %s", ids, refusal, ready[listed])
			}
		})
	}
	s.eachNamelessClaim(ctx, t, "the wildcard alone", commands, func(tenant string, _ map[string]string, claim func(string) ([]string, string)) {
		worker := s.workerToken(tenant, "worker", "*")
		ids, refusal := claim(worker)
		if want := "'commands' is required: neither the request nor the eventTypes of the token name a command"; refusal != want || len(ids) != 0 {
			s.t.Fatalf("got the tasks %q and the refusal %q, want %q", ids, refusal, want)
		}
		if ids, refusal = s.claimsFor(ctx, commands)["batch claim"](worker); len(ids) != len(commands) {
			s.t.Fatalf("the same worker got %d tasks by name (refusal %q), want %d", len(ids), refusal, len(commands))
		}
	})
}

// claimOnStream asks a worker stream for tasks of commands and returns the task
// it is assigned, or the refusal of the Ready.
func (s *bindingSuite) claimOnStream(stream workerv1.WorkerStream_StreamClient, commands ...string) (*workerv1.Task, *workerv1.Refusal) {
	s.t.Helper()
	answer := s.workerAnswer(stream, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: commands, LeaseSeconds: 60}}})
	if refused := answer.GetReadyRefused(); refused != nil {
		return nil, refused.GetRefusal()
	}
	if answer.GetTask() == nil {
		s.t.Fatalf("the stream answered a Ready for %q with %v", commands, answer)
	}
	return answer.GetTask().GetTask(), nil
}

// expectStatus holds the task id to a status, as its tenant reads it.
func (s *bindingSuite) expectStatus(id, want, label string) {
	s.t.Helper()
	r := s.call(http.MethodGet, pathTasks+"/"+id, s.producerToken(isoTenantA), nil)
	if s.expect(r, http.StatusOK, "", label); r.body[keyStatus] != want {
		s.t.Fatalf("%s: the task is %v, want %s (%s)", label, r.body[keyStatus], want, r.raw)
	}
}

// TestTheScopesOfAWorkerTokenDecide is the third row of the table of ADR 0030,
// over HTTP and on the worker stream: a token that names the worker scopes and
// has no eventTypes claims a command it names and finishes the task. It gets no
// reserved command, which takes a token whose eventTypes name it, and a claim
// that names no command is refused, as one under the wildcard is.
func TestTheScopesOfAWorkerTokenDecide(t *testing.T) {
	const command, other, reserved = "scopes-decide", "scopes-decide-too", "cf-scopes-decide"
	s := newBindingSuite(t)
	scopes := strings.Fields(isoWorkerScopes)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	producer := s.producerToken(isoTenantA)
	// The reserved command is created and claimed by a token that names it.
	named := s.scopedToken(isoTenantA, scopes, []string{reserved})
	result := map[string]any{keyStatus: statusCompleted, keyResult: okResult}

	for from, audience := range audiences {
		t.Run(from, func(t *testing.T) {
			s.t = t
			token := s.scopedToken(isoTenantA, scopes, nil, audience)

			// Over HTTP: a claim, a heartbeat and the result.
			id := s.createTask(producer, command)
			claimed := s.call(http.MethodPost, pathClaim, token, map[string]any{keyCommands: []string{command}, fwdLease: 60})
			if s.expect(claimed, http.StatusOK, "", "claim"); claimed.body[keyID] != id || claimed.body[keyWorkerID] != "api-key-of-"+isoTenantA {
				t.Fatalf("claimed %s, want task %s leased to the subject of the token", claimed.raw, id)
			}
			s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", token, map[string]any{fwdExtend: 60}), http.StatusOK, "", "heartbeat")
			s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/result", token, result), http.StatusOK, "", "result")
			s.expectStatus(id, statusCompleted, "finished over HTTP")

			// Several commands in one batch claim, and the tasks given back.
			first, second := s.createTask(producer, command), s.createTask(producer, other)
			batch := s.call(http.MethodPost, pathClaim+"/batch", token, map[string]any{keyCommands: []string{command, other}, "count": 5, fwdLease: 60})
			s.expect(batch, http.StatusOK, "", "batch claim")
			if got, _ := batch.body[keyTasks].([]any); len(got) != 2 {
				t.Fatalf("the batch claim returned %s, want the tasks %s and %s", batch.raw, first, second)
			}
			for _, id := range []string{first, second} {
				s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/result", token, result), http.StatusOK, "", "result of a batch claim")
			}

			// A reserved command is not covered: alone or next to another, the claim
			// is refused and the task stays where it is.
			kept := s.createTask(named, reserved)
			waiting := s.createTask(producer, command)
			for _, path := range []string{pathClaim, pathClaim + "/batch"} {
				for _, commands := range [][]string{{reserved}, {"CF-Scopes-Decide"}, {command, reserved}, {reserved, command}} {
					r := s.call(http.MethodPost, path, token, map[string]any{keyCommands: commands, "count": 2, fwdLease: 60})
					s.expect(r, http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, path+" for "+strings.Join(commands, " and "))
				}
			}
			s.expectStatus(kept, "PENDING", "the reserved task after the claims")
			s.expectStatus(waiting, "PENDING", "the task next to the reserved one")

			// On the stream: the same refusal for a reserved command, and next to
			// another command the Ready is for that one alone.
			stream, worker, err := s.streamAs(ctx, token, "")
			if err != nil || worker != "api-key-of-"+isoTenantA {
				t.Fatalf("the stream opened for %q, %v; want the subject of the token", worker, err)
			}
			defer func() { _ = stream.CloseSend() }()
			if task, refusal := s.claimOnStream(stream, reserved); refusal.GetCode() != domain.ErrEventTypeNotAllowed.Code {
				t.Fatalf("a Ready for the reserved command: %v, %v; want %s", task, refusal, domain.ErrEventTypeNotAllowed.Code)
			}
			task, refusal := s.claimOnStream(stream, reserved, command)
			if refusal != nil || task.GetId() != waiting || task.GetCommand() != command || task.GetTenantId() != isoTenantA {
				t.Fatalf("a Ready for the reserved command and another: %v, %v; want task %s", task, refusal, waiting)
			}
			done := s.workerAnswer(stream, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: waiting, Status: statusCompleted, ResultJson: []byte(`{"ok":true}`)}}})
			if ack := done.GetResultAck(); ack == nil || !ack.GetOk() || ack.GetRefusal() != nil {
				t.Fatalf("the result on the stream was answered with %v", done)
			}
			s.expectStatus(waiting, statusCompleted, "finished on the stream")
			s.expectStatus(kept, "PENDING", "the reserved task after the stream")

			// The token whose eventTypes name the reserved command gets it.
			got := s.call(http.MethodPost, pathClaim, named, map[string]any{keyCommands: []string{reserved}, fwdLease: 60})
			if s.expect(got, http.StatusOK, "", "claim by its name"); got.body[keyID] != kept {
				t.Fatalf("the token that names the reserved command claimed %s, want %s", got.raw, kept)
			}
			s.expect(s.call(http.MethodPost, pathTasks+"/"+kept+"/result", named, result), http.StatusOK, "", "result of the reserved task")
		})
	}

	// What the token may create does not follow from its scopes: a reserved
	// command takes its name in eventTypes, over HTTP and on the producer stream.
	s.t = t
	key := s.scopedToken(isoTenantA, scopes, nil)
	s.expect(s.call(http.MethodPost, pathTasks, key, map[string]any{keyCommand: reserved, keyPayload: 1}), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "create a reserved command")
	if ack := s.streamCreateTask(key, &producerv1.CreateTask{Seq: 1, Command: reserved, Payload: []byte(`1`)}); ack.GetOk() || ack.GetRefusal().GetCode() != domain.ErrEventTypeNotAllowed.Code {
		t.Fatalf("a reserved command created on the stream: %v", ack)
	}
	created := s.createTask(key, command)
	if task, err := s.streamClaim(key, command); err != nil || task.GetId() != created {
		t.Fatalf("the token claimed %v, %v; want the task %s that it created", task, err, created)
	}
}

// TestAClaimUnderNoEventTypesNamesItsCommands: the grant of a token without
// eventTypes lists no command, so nothing stands in for the commands of a claim.
// A claim without any is refused with 400 and leaves every task where it is, on
// both claim routes and on the stream.
func TestAClaimUnderNoEventTypesNamesItsCommands(t *testing.T) {
	commands := []string{"listed", "unlisted"}
	s := newBindingSuite(t)
	scopes := strings.Fields(isoWorkerScopes)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// The names become tenants, so they are plain words.
	for from, audience := range map[string]func(map[string]any){"no list worker audience": forWorkers, "no list producer audience": func(map[string]any) {}} {
		s.eachNamelessClaim(ctx, t, from, commands, func(tenant string, _ map[string]string, claim func(string) ([]string, string)) {
			worker := s.scopedToken(tenant, scopes, nil, audience)
			ids, refusal := claim(worker)
			if want := "'commands' is required: neither the request nor the eventTypes of the token name a command"; refusal != want || len(ids) != 0 {
				s.t.Fatalf("got the tasks %q and the refusal %q, want %q", ids, refusal, want)
			}
			if ids, refusal = s.claimsFor(ctx, commands)["batch claim"](worker); len(ids) != len(commands) {
				s.t.Fatalf("the same worker got %d tasks by name (refusal %q), want %d", len(ids), refusal, len(commands))
			}
		})
	}
}

// TestATokenWithoutEventTypesNeedsAWorkerScopeOfItsOwn is the fourth row of the
// table: without eventTypes a token works only when it names a worker scope. The
// scopes of a producer do not make a worker, and neither does codeq:admin or the
// role ADMIN, which stand for the administrative scopes and for no other.
func TestATokenWithoutEventTypesNeedsAWorkerScopeOfItsOwn(t *testing.T) {
	const command = "no-worker-scope"
	s := newBindingSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin := func(claims map[string]any) { claims["role"] = "ADMIN" }
	id := s.createTask(s.producerToken(isoTenantA), command)
	for from, audience := range audiences {
		for name, token := range map[string]string{
			"no scope":                         s.scopedToken(isoTenantA, nil, nil, audience),
			"codeq:admin alone":                s.scopedToken(isoTenantA, []string{auth.ScopeAdmin}, nil, audience),
			"the role ADMIN":                   s.scopedToken(isoTenantA, nil, nil, audience, admin),
			"codeq:admin and the role ADMIN":   s.scopedToken(isoTenantA, []string{auth.ScopeAdmin}, nil, audience, admin),
			"the scopes of a producer":         s.scopedToken(isoTenantA, []string{auth.ScopeSchedulesManage, auth.ScopeQueuesRead, auth.ScopeTasksCancel}, nil, audience),
			"every scope that is no worker's":  s.scopedToken(isoTenantA, []string{auth.ScopeAdmin, auth.ScopeOperator, auth.ScopeSchedulesManage, auth.ScopeQueuesRead, auth.ScopeQueuesManage, auth.ScopeDLQManage, auth.ScopeTasksCancel}, nil, audience),
			"scopes that look like a worker's": s.scopedToken(isoTenantA, []string{"codeq:claims", "CODEQ:CLAIM", "claim", "codeq:worker", "codeq:*"}, nil, audience),
		} {
			s.expectNoWorker(ctx, token, saysNoWorkerScope, from+", "+name)
			r := s.call(http.MethodPost, pathClaim, token, map[string]any{keyCommands: []string{command}})
			s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, from+", "+name+", a claim by name")
		}
	}
	s.expectStatus(id, "PENDING", "the task that nobody may claim")

	// One worker scope is enough to be a worker, and opens the routes that ask
	// for it and no other.
	heartbeat := s.scopedToken(isoTenantA, []string{auth.ScopeAdmin, auth.ScopeHeartbeat}, nil)
	r := s.call(http.MethodPost, pathClaim, heartbeat, map[string]any{keyCommands: []string{command}})
	if s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, "claim without codeq:claim"); r.body["message"] != "the token lacks the scope codeq:claim" {
		t.Fatalf("a claim with codeq:heartbeat alone: %s", r.raw)
	}
	s.expectStatus(id, "PENDING", "the task after a claim without the scope")
}
