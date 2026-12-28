package tasks

import (
	"cmp"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type batchCreateTaskController struct {
	svc    taskCreator
	limits limits.Limits
}

// NewBatchCreateTaskController serves POST /tasks/batch: one producer creates
// several tasks, at most declared.MaxCreateBatch.
func NewBatchCreateTaskController(svc taskCreator, declared limits.Limits) *batchCreateTaskController {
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
	scope, _ := middleware.GetBindingScope(c)

	results := make([]batchCreateResult, len(req.Tasks))
	var noLeader error // of the first item that no leader took
	stored := false    // whether an item is stored, or may be
	for i, t := range req.Tasks {
		// An item that wrote nothing, a task it joined or the replay of a
		// key, is answered only by a node that a majority takes for the
		// leader. One that was written keeps its answer.
		ctx, confirmed := leaderforward.Item(c)
		task, err := createTask(ctx, c, h.svc, scope, t)
		err = confirmed(err)
		switch domain.CodeOf(err) {
		case "", domain.ErrInternal.Code, domain.ErrOutcomeUnknown.Code:
			stored = true
		case domain.ErrLeaderUnavailable.Code:
			noLeader = cmp.Or(noLeader, err)
		}
		if err != nil {
			e := apierror.Item(c, err)
			results[i] = batchCreateResult{Error: e.Code, Message: e.Message}
			continue
		}
		results[i] = batchCreateResult{Task: task}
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
