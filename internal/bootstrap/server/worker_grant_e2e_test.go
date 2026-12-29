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

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The rules about the command grant of a worker token, its eventTypes, over
// HTTP and on the worker stream.

func TestABlankEventTypeGrantsNothing(t *testing.T) {
	const command = "blank-grant"
	s := newBindingSuite(t)
	scopes := strings.Fields(isoWorkerScopes)
	forWorkers := func(claims map[string]any) { claims[claimAudience] = topicTestWorkerAudience }
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for from, audience := range map[string]func(map[string]any){"a worker's audience": forWorkers, "a producer's audience": func(map[string]any) {}} {
		for _, eventTypes := range [][]string{{""}, {" ", "\t", ""}} {
			token := s.scopedToken(isoTenantA, scopes, eventTypes, audience)
			// Every worker route there is, by the table of scopes.
			asked := 0
			for _, row := range slices.Sorted(maps.Keys(routeScopes)) {
				if len(routeScopes[row]) == 0 || strings.Contains(row, adminPrefix) {
					continue
				}
				r := s.request(row, token)
				s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, from+", "+row)
				if r.body["message"] != "the token has no eventTypes" {
					t.Errorf("%s, %q, %s: %s", from, eventTypes, row, r.raw)
				}
				asked++
			}
			if asked < 9 {
				t.Fatalf("%d worker routes were called, want at least 9", asked)
			}
			if _, _, err := s.streamAs(ctx, token, ""); status.Code(err) != codes.PermissionDenied || status.Convert(err).Message() != "the token has no eventTypes" {
				t.Errorf("%s, %q on the stream: %v, want %s: the token has no eventTypes", from, eventTypes, err, codes.PermissionDenied)
			}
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
	forWorkers := func(claims map[string]any) { claims[claimAudience] = topicTestWorkerAudience }
	for _, row := range []string{"GET /v1/codeq/tasks/:id", "GET /v1/codeq/tasks/:id/result", "GET /v1/codeq/raft/status"} {
		r := s.request(row, s.scopedToken(isoTenantA, scopes, nil, forWorkers))
		s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, row)
		if r.body["message"] != "the token has no eventTypes" {
			t.Errorf("%s: %s", row, r.raw)
		}
		for who, token := range map[string]string{
			"a worker with a grant": s.scopedToken(isoTenantA, scopes, []string{"*"}, forWorkers),
			"a producer":            s.scopedToken(isoTenantA, nil, nil),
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
	commands := []string{listed, "unlisted", string(domain.CmdGenerateMaster), string(domain.CmdGenerateCreative)}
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
