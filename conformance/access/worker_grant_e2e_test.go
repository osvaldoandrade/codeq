package access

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

	"github.com/osvaldoandrade/codeq/conformance/suite"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// The two answers to a valid token that has no grant, on the worker routes
	// and at the end of a worker stream.
	saysNoCommands    = "the eventTypes of the token name no command"
	saysNoWorkerScope = "the token has no worker scope"
)

// forWorkers gives a token the audience of the workers, so that the worker
// validator is the one to accept it.
func forWorkers(claims map[string]any) { claims["aud"] = "codeq-worker" }

// audiences are the two ways a token gets to the worker routes: accepted by the
// worker validator, or by the one of the producers.
var audiences = map[string]func(map[string]any){"a worker's audience": forWorkers, "a producer's audience": func(map[string]any) {}}

// expectNoWorker holds a token to the answer of a token that is no worker's, on
// every worker route there is and on the worker stream.
func expectNoWorker(s *suite.Suite, ctx context.Context, token, says, label string) {
	s.T.Helper()
	asked := 0
	for _, row := range slices.Sorted(maps.Keys(suite.RouteScopes)) {
		if len(suite.RouteScopes[row]) == 0 || strings.Contains(row, "/v1/codeq/admin/") {
			continue
		}
		r := s.Request(row, token)
		s.Expect(r, http.StatusForbidden, domain.ErrForbidden.Code, label+", "+row)
		if r.Body["message"] != says {
			s.T.Errorf("%s, %s: %s, want the message %q", label, row, r.Raw, says)
		}
		asked++
	}
	if asked < 9 {
		s.T.Fatalf("%d worker routes were called, want at least 9", asked)
	}
	if _, _, err := s.StreamAs(ctx, token, ""); status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != says {
		s.T.Errorf("%s on the stream: %v, want %s: %s", label, err, codes.PermissionDenied, says)
	}
}

// TestEventTypesThatNameNothingGrantNothing: a token whose eventTypes are an
// empty list, blank entries or no list at all is restricted to nothing. Its
// worker scopes do not make it a worker, as they do for a token without the
// claim.
func TestEventTypesThatNameNothingGrantNothing(t *testing.T) {
	t.Parallel()
	const command = "blank-grant"
	s := suite.New(t)
	scopes := strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result")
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
			token := s.ScopedToken("tenant-a", scopes, nil, audience, func(claims map[string]any) { claims["eventTypes"] = eventTypes })
			expectNoWorker(s, ctx, token, saysNoCommands, from+", "+name)
		}

		// Next to a command a blank entry is ignored.
		token := s.ScopedToken("tenant-a", scopes, []string{" ", command, ""}, audience)
		id := s.CreateTask(s.ProducerToken("tenant-a"), command)
		r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", token, map[string]any{"leaseSeconds": 60})
		if s.Expect(r, http.StatusOK, "", from+", a command and blanks"); r.Body["id"] != id {
			t.Fatalf("%s: claimed %s, want task %s", from, r.Raw, id)
		}
		id = s.CreateTask(s.ProducerToken("tenant-a"), command)
		if task, err := streamClaim(s, token, command); err != nil || task.GetId() != id {
			t.Fatalf("%s: claimed %v on the stream, %v; want task %s", from, task, err, id)
		}
	}
}

// TestAWorkerTokenWithoutAGrantReadsNothing: some routes take the tokens of producers
// and of workers. A worker token without a grant is neither, and hears what it lacks.
func TestAWorkerTokenWithoutAGrantReadsNothing(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	scopes := strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result")
	for _, row := range []string{"GET /v1/codeq/tasks/:id", "GET /v1/codeq/tasks/:id/result", "GET /v1/codeq/raft/status"} {
		for says, token := range map[string]string{
			saysNoCommands:    s.ScopedToken("tenant-a", scopes, []string{}, forWorkers),
			saysNoWorkerScope: s.ScopedToken("tenant-a", []string{"codeq:admin"}, nil, forWorkers),
		} {
			r := s.Request(row, token)
			s.Expect(r, http.StatusForbidden, domain.ErrForbidden.Code, row)
			if r.Body["message"] != says {
				t.Errorf("%s: %s, want the message %q", row, r.Raw, says)
			}
		}
		for who, token := range map[string]string{
			"a worker with a grant":            s.ScopedToken("tenant-a", scopes, []string{"*"}, forWorkers),
			"a worker by its scopes":           s.ScopedToken("tenant-a", scopes, nil, forWorkers),
			"a worker by one scope":            s.ScopedToken("tenant-a", []string{"codeq:heartbeat"}, nil, forWorkers),
			"a producer":                       s.ScopedToken("tenant-a", nil, nil),
			"a producer with an empty list":    s.ScopedToken("tenant-a", scopes, []string{}),
			"a producer that administers too":  s.ScopedToken("tenant-a", []string{"codeq:admin"}, nil),
			"a producer that works by scopes":  s.ScopedToken("tenant-a", scopes, nil),
			"a producer of a reserved command": s.ScopedToken("tenant-a", nil, []string{"cf-logs"}),
		} {
			if r := s.Request(row, token); !suite.Opened(r) {
				t.Errorf("%s, %s: %d %s", row, who, r.Status, r.Raw)
			}
		}
	}
}

// claimsFor are the ways to claim for commands, over HTTP and on the worker
// stream. Each returns the IDs of the tasks it got, or the message of the
// invalid_request that refused it.
func claimsFor(s *suite.Suite, ctx context.Context, commands []string) map[string]func(token string) ([]string, string) {
	overHTTP := func(path string, body map[string]any) func(string) ([]string, string) {
		if commands != nil {
			body["commands"] = commands
		}
		return func(token string) ([]string, string) {
			s.T.Helper()
			r := s.Call(http.MethodPost, path, token, body)
			if r.Status != http.StatusOK {
				s.Expect(r, http.StatusBadRequest, domain.ErrInvalidRequest.Code, path)
				message, _ := r.Body["message"].(string)
				return nil, message
			}
			tasks, several := r.Body["tasks"].([]any)
			if !several {
				tasks = []any{r.Body}
			}
			var ids []string
			for _, task := range tasks {
				fields, _ := task.(map[string]any)
				id, _ := fields["id"].(string)
				ids = append(ids, id)
			}
			return ids, ""
		}
	}
	onTheStream := func(count int32) func(string) ([]string, string) {
		return func(token string) ([]string, string) {
			s.T.Helper()
			stream, _, err := s.StreamAs(ctx, token, "")
			if err != nil {
				s.T.Fatal(err)
			}
			defer func() { _ = stream.CloseSend() }()
			ready := &workerv1.Ready{Commands: commands, Count: count}
			if err := stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: ready}}); err != nil {
				s.T.Fatal(err)
			}
			event, err := stream.Recv()
			if err != nil {
				s.T.Fatalf("a Ready for %d tasks: %v", count, err)
			}
			if refusal := event.GetReadyRefused().GetRefusal(); refusal != nil {
				if refusal.GetCode() != domain.ErrInvalidRequest.Code {
					s.T.Fatalf("a Ready for %d tasks: %v, want %s", count, refusal, domain.ErrInvalidRequest.Code)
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
		"claim":          overHTTP("/v1/codeq/tasks/claim", map[string]any{}),
		"batch claim":    overHTTP("/v1/codeq/tasks/claim/batch", map[string]any{"count": 4}),
		"Ready":          onTheStream(0),
		"Ready for four": onTheStream(4),
	}
}

// eachNamelessClaim runs check for every way to claim without naming a command.
// Each has a tenant of its own, with one ready task of every command: ready has
// their IDs.
func eachNamelessClaim(ctx context.Context, t *testing.T, s *suite.Suite, name string, commands []string, check func(tenant string, ready map[string]string, claim func(token string) ([]string, string))) {
	t.Helper()
	for what, none := range map[string][]string{"no commands": nil, "only blanks": {" ", ""}} {
		for how, claim := range claimsFor(s, ctx, none) {
			t.Run(name+", "+what+", "+how, func(t *testing.T) {
				s.T = t
				tenant := strings.NewReplacer(" ", "-", ",", "").Replace(strings.ToLower(name + " " + what + " " + how))
				ready := map[string]string{}
				for _, command := range commands {
					ready[command] = s.CreateTask(s.ProducerToken(tenant), command)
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
	t.Parallel()
	const listed = "listed"
	commands := []string{listed, "unlisted", "GENERATE_MASTER", "GENERATE_CREATIVE"}
	s := suite.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for name, grant := range map[string][]string{
		"a list":                 {listed},
		"a list and a blank":     {" ", listed},
		"the wildcard in a list": {listed, "*"},
	} {
		eachNamelessClaim(ctx, t, s, name, commands, func(tenant string, ready map[string]string, claim func(string) ([]string, string)) {
			ids, refusal := claim(s.WorkerToken(tenant, "worker", grant...))
			if refusal != "" || !slices.Equal(ids, []string{ready[listed]}) {
				s.T.Fatalf("got the tasks %q and the refusal %q, want the one of the listed command, %s", ids, refusal, ready[listed])
			}
		})
	}
	eachNamelessClaim(ctx, t, s, "the wildcard alone", commands, func(tenant string, _ map[string]string, claim func(string) ([]string, string)) {
		worker := s.WorkerToken(tenant, "worker", "*")
		ids, refusal := claim(worker)
		if want := "'commands' is required: neither the request nor the eventTypes of the token name a command"; refusal != want || len(ids) != 0 {
			s.T.Fatalf("got the tasks %q and the refusal %q, want %q", ids, refusal, want)
		}
		if ids, refusal = claimsFor(s, ctx, commands)["batch claim"](worker); len(ids) != len(commands) {
			s.T.Fatalf("the same worker got %d tasks by name (refusal %q), want %d", len(ids), refusal, len(commands))
		}
	})
}

// claimOnStream asks a worker stream for tasks of commands and returns the task
// it is assigned, or the refusal of the Ready.
func claimOnStream(s *suite.Suite, stream workerv1.WorkerStream_StreamClient, commands ...string) (*workerv1.Task, *workerv1.Refusal) {
	s.T.Helper()
	answer := s.WorkerAnswer(stream, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: commands, LeaseSeconds: 60}}})
	if refused := answer.GetReadyRefused(); refused != nil {
		return nil, refused.GetRefusal()
	}
	if answer.GetTask() == nil {
		s.T.Fatalf("the stream answered a Ready for %q with %v", commands, answer)
	}
	return answer.GetTask().GetTask(), nil
}

// expectStatus holds the task id to a status, as its tenant reads it.
func expectStatus(s *suite.Suite, id, want, label string) {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, s.ProducerToken("tenant-a"), nil)
	if s.Expect(r, http.StatusOK, "", label); r.Body["status"] != want {
		s.T.Fatalf("%s: the task is %v, want %s (%s)", label, r.Body["status"], want, r.Raw)
	}
}

// TestTheScopesOfAWorkerTokenDecide is the third row of the table of ADR 0030,
// over HTTP and on the worker stream: a token that names the worker scopes and
// has no eventTypes claims a command it names and finishes the task. It gets no
// reserved command, which takes a token whose eventTypes name it, and a claim
// that names no command is refused, as one under the wildcard is.
func TestTheScopesOfAWorkerTokenDecide(t *testing.T) {
	t.Parallel()
	const command, other, reserved = "scopes-decide", "scopes-decide-too", "cf-scopes-decide"
	s := suite.New(t)
	scopes := strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	producer := s.ProducerToken("tenant-a")
	// The reserved command is created and claimed by a token that names it.
	named := s.ScopedToken("tenant-a", scopes, []string{reserved})
	result := map[string]any{"status": "COMPLETED", "result": suite.OkResult}

	for from, audience := range audiences {
		t.Run(from, func(t *testing.T) {
			s.T = t
			token := s.ScopedToken("tenant-a", scopes, nil, audience)

			// Over HTTP: a claim, a heartbeat and the result.
			id := s.CreateTask(producer, command)
			claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", token, map[string]any{"commands": []string{command}, "leaseSeconds": 60})
			if s.Expect(claimed, http.StatusOK, "", "claim"); claimed.Body["id"] != id || claimed.Body[keyWorkerID] != "api-key-of-tenant-a" {
				t.Fatalf("claimed %s, want task %s leased to the subject of the token", claimed.Raw, id)
			}
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", token, map[string]any{"extendSeconds": 60}), http.StatusOK, "", "heartbeat")
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", token, result), http.StatusOK, "", "result")
			expectStatus(s, id, "COMPLETED", "finished over HTTP")

			// Several commands in one batch claim, and the tasks given back.
			first, second := s.CreateTask(producer, command), s.CreateTask(producer, other)
			batch := s.Call(http.MethodPost, "/v1/codeq/tasks/claim/batch", token, map[string]any{"commands": []string{command, other}, "count": 5, "leaseSeconds": 60})
			s.Expect(batch, http.StatusOK, "", "batch claim")
			if got, _ := batch.Body["tasks"].([]any); len(got) != 2 {
				t.Fatalf("the batch claim returned %s, want the tasks %s and %s", batch.Raw, first, second)
			}
			for _, id := range []string{first, second} {
				s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", token, result), http.StatusOK, "", "result of a batch claim")
			}

			// A reserved command is not covered: alone or next to another, the claim
			// is refused and the task stays where it is.
			kept := s.CreateTask(named, reserved)
			waiting := s.CreateTask(producer, command)
			for _, path := range []string{"/v1/codeq/tasks/claim", "/v1/codeq/tasks/claim/batch"} {
				for _, commands := range [][]string{{reserved}, {"CF-Scopes-Decide"}, {command, reserved}, {reserved, command}} {
					r := s.Call(http.MethodPost, path, token, map[string]any{"commands": commands, "count": 2, "leaseSeconds": 60})
					s.Expect(r, http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, path+" for "+strings.Join(commands, " and "))
				}
			}
			expectStatus(s, kept, "PENDING", "the reserved task after the claims")
			expectStatus(s, waiting, "PENDING", "the task next to the reserved one")

			// On the stream: the same refusal for a reserved command, and next to
			// another command the Ready is for that one alone.
			stream, worker, err := s.StreamAs(ctx, token, "")
			if err != nil || worker != "api-key-of-tenant-a" {
				t.Fatalf("the stream opened for %q, %v; want the subject of the token", worker, err)
			}
			defer func() { _ = stream.CloseSend() }()
			if task, refusal := claimOnStream(s, stream, reserved); refusal.GetCode() != domain.ErrEventTypeNotAllowed.Code {
				t.Fatalf("a Ready for the reserved command: %v, %v; want %s", task, refusal, domain.ErrEventTypeNotAllowed.Code)
			}
			task, refusal := claimOnStream(s, stream, reserved, command)
			if refusal != nil || task.GetId() != waiting || task.GetCommand() != command || task.GetTenantId() != "tenant-a" {
				t.Fatalf("a Ready for the reserved command and another: %v, %v; want task %s", task, refusal, waiting)
			}
			done := s.WorkerAnswer(stream, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: waiting, Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)}}})
			if ack := done.GetResultAck(); ack == nil || !ack.GetOk() || ack.GetRefusal() != nil {
				t.Fatalf("the result on the stream was answered with %v", done)
			}
			expectStatus(s, waiting, "COMPLETED", "finished on the stream")
			expectStatus(s, kept, "PENDING", "the reserved task after the stream")

			// The token whose eventTypes name the reserved command gets it.
			got := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", named, map[string]any{"commands": []string{reserved}, "leaseSeconds": 60})
			if s.Expect(got, http.StatusOK, "", "claim by its name"); got.Body["id"] != kept {
				t.Fatalf("the token that names the reserved command claimed %s, want %s", got.Raw, kept)
			}
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+kept+"/result", named, result), http.StatusOK, "", "result of the reserved task")
		})
	}

	// What the token may create does not follow from its scopes: a reserved
	// command takes its name in eventTypes, over HTTP and on the producer stream.
	s.T = t
	key := s.ScopedToken("tenant-a", scopes, nil)
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", key, map[string]any{"command": reserved, "payload": 1}), http.StatusForbidden, domain.ErrEventTypeNotAllowed.Code, "create a reserved command")
	if ack := s.StreamCreateTask(key, &producerv1.CreateTask{Seq: 1, Command: reserved, Payload: []byte(`1`)}); ack.GetOk() || ack.GetRefusal().GetCode() != domain.ErrEventTypeNotAllowed.Code {
		t.Fatalf("a reserved command created on the stream: %v", ack)
	}
	created := s.CreateTask(key, command)
	if task, err := streamClaim(s, key, command); err != nil || task.GetId() != created {
		t.Fatalf("the token claimed %v, %v; want the task %s that it created", task, err, created)
	}
}

// TestAClaimUnderNoEventTypesNamesItsCommands: the grant of a token without
// eventTypes lists no command, so nothing stands in for the commands of a claim.
// A claim without any is refused with 400 and leaves every task where it is, on
// both claim routes and on the stream.
func TestAClaimUnderNoEventTypesNamesItsCommands(t *testing.T) {
	t.Parallel()
	commands := []string{"listed", "unlisted"}
	s := suite.New(t)
	scopes := strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// The names become tenants, so they are plain words.
	for from, audience := range map[string]func(map[string]any){"no list worker audience": forWorkers, "no list producer audience": func(map[string]any) {}} {
		eachNamelessClaim(ctx, t, s, from, commands, func(tenant string, _ map[string]string, claim func(string) ([]string, string)) {
			worker := s.ScopedToken(tenant, scopes, nil, audience)
			ids, refusal := claim(worker)
			if want := "'commands' is required: neither the request nor the eventTypes of the token name a command"; refusal != want || len(ids) != 0 {
				s.T.Fatalf("got the tasks %q and the refusal %q, want %q", ids, refusal, want)
			}
			if ids, refusal = claimsFor(s, ctx, commands)["batch claim"](worker); len(ids) != len(commands) {
				s.T.Fatalf("the same worker got %d tasks by name (refusal %q), want %d", len(ids), refusal, len(commands))
			}
		})
	}
}

// TestATokenWithoutEventTypesNeedsAWorkerScopeOfItsOwn is the fourth row of the
// table: without eventTypes a token works only when it names a worker scope. The
// scopes of a producer do not make a worker, and neither does codeq:admin or the
// role ADMIN, which stand for the administrative scopes and for no other.
func TestATokenWithoutEventTypesNeedsAWorkerScopeOfItsOwn(t *testing.T) {
	t.Parallel()
	const command = "no-worker-scope"
	s := suite.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin := func(claims map[string]any) { claims["role"] = "ADMIN" }
	id := s.CreateTask(s.ProducerToken("tenant-a"), command)
	for from, audience := range audiences {
		for name, token := range map[string]string{
			"no scope":                         s.ScopedToken("tenant-a", nil, nil, audience),
			"codeq:admin alone":                s.ScopedToken("tenant-a", []string{"codeq:admin"}, nil, audience),
			"the role ADMIN":                   s.ScopedToken("tenant-a", nil, nil, audience, admin),
			"codeq:admin and the role ADMIN":   s.ScopedToken("tenant-a", []string{"codeq:admin"}, nil, audience, admin),
			"the scopes of a producer":         s.ScopedToken("tenant-a", []string{"codeq:schedules:manage", "codeq:queues:read", "codeq:tasks:cancel"}, nil, audience),
			"every scope that is no worker's":  s.ScopedToken("tenant-a", []string{"codeq:admin", "codeq:operator", "codeq:schedules:manage", "codeq:queues:read", "codeq:queues:manage", "codeq:dlq:manage", "codeq:tasks:cancel"}, nil, audience),
			"scopes that look like a worker's": s.ScopedToken("tenant-a", []string{"codeq:claims", "CODEQ:CLAIM", "claim", "codeq:worker", "codeq:*"}, nil, audience),
		} {
			expectNoWorker(s, ctx, token, saysNoWorkerScope, from+", "+name)
			r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", token, map[string]any{"commands": []string{command}})
			s.Expect(r, http.StatusForbidden, domain.ErrForbidden.Code, from+", "+name+", a claim by name")
		}
	}
	expectStatus(s, id, "PENDING", "the task that nobody may claim")

	// One worker scope is enough to be a worker, and opens the routes that ask
	// for it and no other.
	heartbeat := s.ScopedToken("tenant-a", []string{"codeq:admin", "codeq:heartbeat"}, nil)
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", heartbeat, map[string]any{"commands": []string{command}})
	if s.Expect(r, http.StatusForbidden, domain.ErrForbidden.Code, "claim without codeq:claim"); r.Body["message"] != "the token lacks the scope codeq:claim" {
		t.Fatalf("a claim with codeq:heartbeat alone: %s", r.Raw)
	}
	expectStatus(s, id, "PENDING", "the task after a claim without the scope")
}
