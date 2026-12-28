package tasks

import (
	"cmp"
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type batchCreateTaskController struct {
	svc    batchCreator
	limits limits.Limits
}

// NewBatchCreateTaskController serves POST /tasks/batch: one producer creates
// several tasks, at most declared.MaxCreateBatch.
func NewBatchCreateTaskController(svc batchCreator, declared limits.Limits) *batchCreateTaskController {
	return &batchCreateTaskController{svc, declared}
}

type batchCreateReq struct {
	Tasks []createReq `json:"tasks" binding:"required,min=1"`
}

// batchCreateResult is the answer for one item: its task, or the code and the
// message of an error response.
type batchCreateResult struct {
	Task    *domain.Task `json:"task,omitempty"`
	Error   string       `json:"error,omitempty"`
	Message string       `json:"message,omitempty"`
}

func (h *batchCreateTaskController) Handle(c *gin.Context) {
	var req batchCreateReq
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, apierror.Body(err))
		return
	}
	if err := h.limits.CreateBatch(len(req.Tasks)); err != nil {
		respondError(c, err)
		return
	}
	if denyBindingBatch(c, req.Tasks) || denyReservedBatch(c, req.Tasks) {
		return
	}

	results := make([]batchCreateResult, len(req.Tasks))
	var noLeader error // of the first item that no leader took
	stored := false    // whether an item is stored, or may be
	for i, created := range h.create(c, req.Tasks) {
		switch domain.CodeOf(created.Err) {
		case "", domain.ErrInternal.Code, domain.ErrOutcomeUnknown.Code:
			stored = true
		case domain.ErrLeaderUnavailable.Code:
			noLeader = cmp.Or(noLeader, created.Err)
		}
		if created.Err != nil {
			e := apierror.Item(c, created.Err)
			results[i] = batchCreateResult{Error: e.Code, Message: e.Message}
			continue
		}
		results[i] = batchCreateResult{Task: created.Task}
	}
	if noLeader != nil && !stored {
		// This node stopped leading before it stored an item, so the new leader can
		// take all of the batch. It refuses again the items that were refused here
		// for themselves.
		respondError(c, noLeader)
		return
	}
	c.JSON(http.StatusOK, gin.H{"results": results})
}

// create creates the tasks of a batch together and returns the outcome of each item.
func (h *batchCreateTaskController) create(c *gin.Context, tasks []createReq) []coretask.Created {
	scope, _ := middleware.GetBindingScope(c)
	out, confirmed := make([]coretask.Created, len(tasks)), make([]func(err error) error, len(tasks))
	creates, items := make([]coretask.Create, 0, len(tasks)), make([]int, 0, len(tasks))
	for i, t := range tasks {
		var ctx context.Context
		ctx, confirmed[i] = leaderforward.Item(c)
		create, err := newCreate(ctx, c, scope, t)
		if err != nil {
			out[i].Err = err
			continue
		}
		creates, items = append(creates, create), append(items, i)
	}
	for n, created := range h.svc.CreateTasks(creates) {
		created.Task, created.Err = createdTask(c, scope, created.Task, created.Err)
		out[items[n]] = created
	}
	// An item that wrote nothing, a task it joined or the replay of a key, is
	// answered only by a node that a majority takes for the leader. One that was
	// written keeps its answer.
	for i := range out {
		out[i].Err = confirmed[i](out[i].Err)
	}
	return out
}

// denyBindingBatch authorizes every item of a Publish-binding batch before
// any enqueue. The first failing item refuses the whole batch with its index,
// so a batch is all-or-nothing for authorization (platform ADR-0022 C1.2).
func denyBindingBatch(c *gin.Context, tasks []createReq) bool {
	scope, ok := middleware.GetBindingScope(c)
	if !ok {
		return false
	}
	for i, t := range tasks {
		if refusal, reason := publishDenial(scope, t.Command, t.Webhook); refusal != nil {
			middleware.DenyBinding(c, scope, refusal, reason, gin.H{"index": i})
			return true
		}
	}
	return false
}

// denyReservedBatch refuses the whole batch before any enqueue when one item
// names a reserved cf- command the producer's grant does not name, with that
// item's index (CFP-122 contracts §8).
func denyReservedBatch(c *gin.Context, tasks []createReq) bool {
	grant := middleware.ProducerCommandGrant(c)
	for i, t := range tasks {
		if !grant.MayCreate(t.Command) {
			middleware.DenyReservedCreate(c, t.Command, gin.H{"index": i})
			return true
		}
	}
	return false
}
