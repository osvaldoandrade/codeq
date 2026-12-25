package tasks

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestClaimsNobodyReceivesAreGivenBack: a caller that hangs up while the
// server claims for it loses the answer, not the tasks. Every task claimed for
// that request goes back, whichever claim of a batch the caller left at.
func TestClaimsNobodyReceivesAreGivenBack(t *testing.T) {
	one := func(s taskClaimer) gin.HandlerFunc { return NewClaimTaskController(s).Handle }
	batch := func(s taskClaimer) gin.HandlerFunc { return NewBatchClaimTaskController(s, testLimits).Handle }
	const stays = 0
	for name, tc := range map[string]struct {
		handle func(taskClaimer) gin.HandlerFunc
		body   string
		leaves int // the claim during which the caller hangs up
	}{
		"one task":                        {one, `{}`, 1},
		"one task, the caller stays":      {one, `{}`, stays},
		"a batch, at its last claim":      {batch, `{"count":3}`, 3},
		"a batch, before its last claim":  {batch, `{"count":5}`, 2},
		"a batch, and the caller stays":   {batch, `{"count":3}`, stays},
		"a batch, at the first of claims": {batch, `{"count":4}`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			var claimed []*domain.Task
			svc := &mockSchedulerService{claimFunc: func(ctx context.Context, _ string, _ []domain.Command, _, _ int, _ string) (*domain.Task, bool, error) {
				if err := ctx.Err(); err != nil {
					return nil, false, err // a claim is not started for a caller that has gone
				}
				task := &domain.Task{ID: "t" + strconv.Itoa(len(claimed)+1)}
				claimed = append(claimed, task)
				if len(claimed) == tc.leaves {
					hangUp()
				}
				return task, true, nil
			}}
			c, rec := newTestContext(t, bytes.NewBufferString(tc.body))
			c.Request = c.Request.WithContext(ctx)
			setWorkerClaims(c, scopeWorkerID, []string{"*"})
			tc.handle(svc)(c)
			c.Writer.WriteHeaderNow()

			if tc.leaves == stays {
				if rec.Code != http.StatusOK || len(svc.released) != 0 {
					t.Fatalf("status %d, %d tasks given back; want 200 and none", rec.Code, len(svc.released))
				}
				return
			}
			if len(claimed) != tc.leaves || !slices.Equal(svc.released, claimed) {
				t.Fatalf("%d tasks claimed, %d given back; want %d and every one", len(claimed), len(svc.released), tc.leaves)
			}
			if rec.Code == http.StatusOK || rec.Body.Len() != 0 {
				t.Fatalf("answered %d %q for tasks that were given back", rec.Code, rec.Body.String())
			}
		})
	}
}
