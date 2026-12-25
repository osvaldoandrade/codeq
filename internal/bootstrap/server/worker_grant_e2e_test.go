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

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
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
				s.expect(r, http.StatusUnauthorized, domain.ErrUnauthorized.Code, from+", "+row)
				if r.body["message"] != "the token has no eventTypes" {
					t.Errorf("%s, %q, %s: %s", from, eventTypes, row, r.raw)
				}
				asked++
			}
			if asked < 10 {
				t.Fatalf("%d worker routes were called, want at least 10", asked)
			}
			if _, _, err := s.streamAs(ctx, token, ""); status.Code(err) != codes.Unauthenticated {
				t.Errorf("%s, %q on the stream: %v, want %s", from, eventTypes, err, codes.Unauthenticated)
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

// claimsWithoutCommands are the ways to claim without naming a command, over
// HTTP and on the worker stream, by the number of tasks they ask for. Each
// returns the IDs of the tasks it got.
func (s *bindingSuite) claimsWithoutCommands(ctx context.Context) map[string]struct {
	count int
	claim func(token string) []string
} {
	overHTTP := func(path string, body map[string]any) func(string) []string {
		return func(token string) []string {
			s.t.Helper()
			r := s.call(http.MethodPost, path, token, body)
			s.expect(r, http.StatusOK, "", path)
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
			return ids
		}
	}
	onTheStream := func(count int32) func(string) []string {
		return func(token string) []string {
			s.t.Helper()
			stream, _, err := s.streamAs(ctx, token, "")
			if err != nil {
				s.t.Fatal(err)
			}
			defer func() { _ = stream.CloseSend() }()
			if err := stream.Send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Ready{Ready: &workerpb.Ready{Count: count}}}); err != nil {
				s.t.Fatal(err)
			}
			event, err := stream.Recv()
			if err != nil || event.GetError() != nil {
				s.t.Fatalf("a Ready for %d tasks: %v, %v", count, event, err)
			}
			tasks := event.GetTaskBatch().GetTasks()
			if one := event.GetTask().GetTask(); one != nil {
				tasks = append(tasks, one)
			}
			var ids []string
			for _, task := range tasks {
				ids = append(ids, task.GetId())
			}
			return ids
		}
	}
	return map[string]struct {
		count int
		claim func(string) []string
	}{
		"claim":          {1, overHTTP(pathClaim, map[string]any{})},
		"batch claim":    {4, overHTTP(pathClaim+"/batch", map[string]any{"count": 4})},
		"Ready":          {1, onTheStream(0)},
		"Ready for four": {4, onTheStream(4)},
	}
}

// TestAClaimWithoutCommands: under a grant that lists commands it is for those.
// Under a grant that holds the wildcard it is, until v0.7.0, for the two
// commands codeQ began with, whatever else the grant lists.
func TestAClaimWithoutCommands(t *testing.T) {
	const listed = "listed"
	master, creative := string(domain.CmdGenerateMaster), string(domain.CmdGenerateCreative)
	s := newBindingSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for name, tc := range map[string]struct{ grant, want []string }{
		"a list":                 {[]string{listed}, []string{listed}},
		"a list and a blank":     {[]string{" ", listed}, []string{listed}},
		"the wildcard":           {[]string{"*"}, []string{creative, master}},
		"the wildcard in a list": {[]string{listed, "*"}, []string{creative, master}},
	} {
		for how, way := range s.claimsWithoutCommands(ctx) {
			t.Run(name+", "+how, func(t *testing.T) {
				s.t = t
				// A tenant of its own, with one ready task of each command.
				tenant := strings.ReplaceAll(strings.ToLower("tenant with "+name+" "+how), " ", "-")
				producer := s.producerToken(tenant)
				commandOf := map[string]string{}
				for _, command := range []string{listed, "unlisted", master, creative} {
					commandOf[s.createTask(producer, command)] = command
				}
				var got []string
				for _, id := range way.claim(s.workerToken(tenant, "worker", tc.grant...)) {
					got = append(got, commandOf[id])
				}
				slices.Sort(got)
				if way.count > 1 && !slices.Equal(got, tc.want) {
					t.Fatalf("got tasks of %q, want %q", got, tc.want)
				}
				if way.count == 1 && (len(got) != 1 || !slices.Contains(tc.want, got[0])) {
					t.Fatalf("got tasks of %q, want one of %q", got, tc.want)
				}
			})
		}
	}
}
