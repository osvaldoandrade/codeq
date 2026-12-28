package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type submitResultController struct{ svc services.ResultsService }

func NewSubmitResultController(s services.ResultsService) *submitResultController {
	return &submitResultController{svc: s}
}

// Handle answers 200 with the stored result, or the error of a lease-holder
// operation: 404 task_not_found, 409 task_not_in_progress or 403
// not_lease_owner.
func (h *submitResultController) Handle(c *gin.Context) {
	id := c.Param("id")
	var req domain.SubmitResultRequest
	if err := bindResults(c, &req); err != nil {
		respondError(c, apierror.Body(err))
		return
	}
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		respondError(c, domain.ErrUnauthorized)
		return
	}
	if denyUnlessBindingOwner(c, id, resultsLookup(h.svc.Get)) {
		return
	}
	// The lease holder is the token's worker inside the token's tenant; the
	// body never names either.
	req.WorkerID = claims.Subject
	req.TenantID = middleware.GetTenantID(c)
	rec, err := h.svc.Submit(c.Request.Context(), id, req)
	if err != nil {
		respondError(c, err)
		return
	}
	// A result is stored exactly when its task is finished, so this answer
	// is about what was written.
	leaderforward.Stored(c)
	c.JSON(http.StatusOK, rec)
}
