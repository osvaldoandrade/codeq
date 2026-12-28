package tasks

import (
	"cmp"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type batchSubmitResultController struct {
	svc    services.ResultsService
	limits limits.Limits
}

// NewBatchSubmitResultController serves POST /tasks/batch/results: one worker
// submits several results, at most declared.MaxResultBatch.
func NewBatchSubmitResultController(s services.ResultsService, declared limits.Limits) *batchSubmitResultController {
	return &batchSubmitResultController{svc: s, limits: declared}
}

type batchResultItem struct {
	TaskID string `json:"taskId" binding:"required"`
	domain.SubmitResultRequest
}

type batchSubmitReq struct {
	Results []batchResultItem `json:"results" binding:"required,min=1"`
}

// batchSubmitResult is the answer for one item: its stored result, or the
// code and the message of an error response.
type batchSubmitResult struct {
	TaskID  string               `json:"taskId"`
	Result  *domain.ResultRecord `json:"result,omitempty"`
	Error   string               `json:"error,omitempty"`
	Message string               `json:"message,omitempty"`
}

func (h *batchSubmitResultController) Handle(c *gin.Context) {
	var req batchSubmitReq
	if err := bindResults(c, &req); err != nil {
		respondError(c, apierror.Body(err))
		return
	}
	if err := h.limits.ResultBatch(len(req.Results)); err != nil {
		respondError(c, err)
		return
	}

	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		respondError(c, domain.ErrUnauthorized)
		return
	}

	// Convert to service batch items. Every item is submitted as the token's
	// worker inside the token's tenant; the body never names either.
	tenantID := middleware.GetTenantID(c)
	items := make([]domain.BatchSubmitItem, len(req.Results))
	for i, item := range req.Results {
		item.WorkerID = claims.Subject
		item.TenantID = tenantID
		items[i] = domain.BatchSubmitItem{
			TaskID:              item.TaskID,
			SubmitResultRequest: item.SubmitResultRequest,
		}
	}

	// Use batch submit for optimized RTT reduction
	responses, err := h.submitAuthorized(c, items)
	if err != nil {
		// No valid item was stored, for a reason that has nothing to do with
		// the items: one answer for all of them, or a forward to the leader.
		respondError(c, err)
		return
	}

	// Convert to response format
	batchResults := make([]batchSubmitResult, len(responses))
	var noLeader error // of the first item that no leader took
	stored := false    // whether a result is stored, or may be
	for i, resp := range responses {
		// A result without an error is stored. A refusal was read from the
		// store, a task that looks finished for example, and stands only on
		// a node that a majority takes for the leader.
		resp.Err = leaderforward.ConfirmRefusal(c, resp.Err)
		switch domain.CodeOf(resp.Err) {
		case "", domain.ErrInternal.Code, domain.ErrOutcomeUnknown.Code:
			stored = true
		case domain.ErrLeaderUnavailable.Code:
			noLeader = cmp.Or(noLeader, resp.Err)
		}
		if resp.Err != nil {
			e := apierror.Item(c, resp.Err)
			batchResults[i] = batchSubmitResult{TaskID: resp.TaskID, Error: e.Code, Message: e.Message}
		} else {
			batchResults[i] = batchSubmitResult{TaskID: resp.TaskID, Result: resp.Result}
		}
	}
	if noLeader != nil && !stored {
		// This node stored none of the results and its leadership was not
		// confirmed, so the leader can take all of the batch. It refuses
		// again the results that were refused here for themselves.
		respondError(c, noLeader)
		return
	}

	c.JSON(http.StatusOK, gin.H{"results": batchResults})
}

// submitAuthorized submits the batch. For a Subscribe-binding token every
// item is first checked with the strict binding owner rule; refused items get
// the per-item error not_lease_owner and are never submitted, preserving the
// route's per-item result semantics. Other token kinds are unchanged.
func (h *batchSubmitResultController) submitAuthorized(c *gin.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	scope, ok := middleware.GetBindingScope(c)
	if !ok {
		return h.svc.BatchSubmit(c.Request.Context(), items)
	}
	lookup := resultsLookup(h.svc.Get)
	responses := make([]domain.BatchSubmitResponse, len(items))
	allowed := make([]domain.BatchSubmitItem, 0, len(items))
	positions := make([]int, 0, len(items))
	for i, item := range items {
		if !bindingOwnsTask(scope, lookup(c.Request.Context(), item.TaskID)) {
			middleware.RecordBindingDenial(reasonNotOwner, c.FullPath())
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Err: domain.ErrNotLeaseOwner}
			continue
		}
		allowed = append(allowed, item)
		positions = append(positions, i)
	}
	if len(allowed) == 0 {
		return responses, nil
	}
	submitted, err := h.svc.BatchSubmit(c.Request.Context(), allowed)
	if err != nil {
		return nil, err
	}
	if len(submitted) != len(allowed) {
		return nil, errors.New("batch submit returned a mismatched result count")
	}
	for j, response := range submitted {
		responses[positions[j]] = response
	}
	return responses, nil
}
