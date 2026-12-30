package tasks

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestAClaimIsHeldToTheGrantOfItsToken: both claim routes ask authclaims.Grant
// what the token of the request may claim. A token with eventTypes claims what
// the list allows. One without the claim that names a worker scope claims every
// command that is not reserved, and names its commands. The middleware refuses a
// token without a grant before it gets here; the routes grant it nothing either.
func TestAClaimIsHeldToTheGrantOfItsToken(t *testing.T) {
	const render, reserved = "render", "cf-logs"
	worker := []string{auth.ScopeClaim, auth.ScopeResult}
	for name, tc := range map[string]struct {
		scopes, eventTypes []string
		commands           []string
		// refused is true for a claim that the grant does not cover. Any other
		// reaches the scheduler, for the commands in claimed.
		refused bool
		claimed []domain.Command
	}{
		"a list, and no command":             {worker, []string{render}, nil, false, []domain.Command{render}},
		"a list, and a command outside it":   {worker, []string{render}, []string{"export"}, true, nil},
		"the wildcard, and a command":        {worker, []string{"*"}, []string{render}, false, []domain.Command{render}},
		"the wildcard, and a reserved one":   {worker, []string{"*"}, []string{reserved}, true, nil},
		"a list that names a reserved one":   {worker, []string{reserved}, []string{reserved}, false, []domain.Command{reserved}},
		"no event types, a command":          {worker, nil, []string{render}, false, []domain.Command{render}},
		"no event types, several commands":   {worker, nil, []string{"export", render}, false, []domain.Command{"export", render}},
		"no event types, a reserved command": {worker, nil, []string{reserved}, true, nil},
		"no event types, a reserved in caps": {worker, nil, []string{"CF-Logs"}, true, nil},
		"no event types, one of each":        {worker, nil, []string{render, reserved}, true, nil},
		// The grant names no command, so the scheduler gets none and answers
		// 400 invalid_request.
		"no event types, and no command": {worker, nil, nil, false, nil},
		"no event types, only blanks":    {worker, nil, []string{" ", ""}, false, nil},

		"an empty list":                     {worker, []string{}, []string{render}, true, nil},
		"an empty list, a reserved command": {worker, []string{}, []string{reserved}, true, nil},
		"blank entries":                     {worker, []string{"", " "}, []string{render}, true, nil},
		"no event types, an administrator":  {[]string{auth.ScopeAdmin}, nil, []string{render}, true, nil},
		"no event types, no scope":          {nil, nil, []string{render}, true, nil},
	} {
		for route, handle := range map[string]func(*mockSchedulerService) gin.HandlerFunc{
			"claim": func(s *mockSchedulerService) gin.HandlerFunc { return NewClaimTaskController(s).Handle },
			"batch claim": func(s *mockSchedulerService) gin.HandlerFunc {
				return NewBatchClaimTaskController(s, testLimits).Handle
			},
		} {
			var asked [][]domain.Command
			svc := &mockSchedulerService{
				claimFunc: func(_ context.Context, _ string, commands []domain.Command, _, _ int, _ string) (*domain.Task, bool, error) {
					asked = append(asked, commands)
					return nil, false, nil
				},
			}
			body := map[string]any{"count": 1}
			if tc.commands != nil {
				body["commands"] = tc.commands
			}
			ctx, rec := newTestContext(t, jsonBody(t, body))
			ctx.Set("workerClaims", &auth.Claims{Subject: "worker-1", Scopes: tc.scopes, EventTypes: tc.eventTypes})
			handle(svc)(ctx)

			what := name + ", " + route
			if tc.refused {
				expectError(t, what, rec, domain.ErrEventTypeNotAllowed)
				if len(asked) != 0 {
					t.Errorf("%s: the scheduler was asked for %q", what, asked)
				}
				continue
			}
			if got := ctx.Writer.Status(); got != http.StatusNoContent || len(asked) != 1 || !slices.Equal(asked[0], tc.claimed) {
				t.Errorf("%s: %d %s, and the scheduler was asked for %q; want one claim for %q", what, got, rec.Body, asked, tc.claimed)
			}
		}
	}
}
