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
