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
// that request goes back, also the part of a batch that was there when the caller left.
func TestClaimsNobodyReceivesAreGivenBack(t *testing.T) {
	one := func(s *mockSchedulerService) gin.HandlerFunc { return NewClaimTaskController(s).Handle }
	batch := func(s *mockSchedulerService) gin.HandlerFunc {
		return NewBatchClaimTaskController(s, testLimits).Handle
	}
	const stays = 0
	for name, tc := range map[string]struct {
		handle func(*mockSchedulerService) gin.HandlerFunc
		body   string
		leaves int // how many tasks are claimed when the caller hangs up
	}{
		"one task":                   {one, `{}`, 1},
		"one task, the caller stays": {one, `{}`, stays},
		"a full batch":               {batch, `{"count":3}`, 3},
		"a part of a batch":          {batch, `{"count":5}`, 2},
		"a batch, the caller stays":  {batch, `{"count":3}`, stays},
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
