package tasks

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/internal/upcoming"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type submitResultController struct{ svc services.ResultsService }

func NewSubmitResultController(s services.ResultsService) *submitResultController {
	return &submitResultController{svc: s}
}

func (h *submitResultController) Handle(c *gin.Context) {
	id := c.Param("id")
	var req domain.SubmitResultRequest
	size, err := bindJSON(c, &req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing worker claims"})
		return
	}
	if denyUnlessBindingOwner(c, id, resultsLookup(h.svc.Get)) {
		return
	}
	// The lease holder is the token's worker inside the token's tenant; the
	// body never names either.
	req.WorkerID = claims.Subject
	req.TenantID = middleware.GetTenantID(c)
	middleware.WarnUpcoming(c, upcoming.BodyTooLarge(size))
	rec, err := h.svc.Submit(c.Request.Context(), id, req)
	if err != nil {
		// Forward "not leader" before the per-error status map
		// — otherwise a NotLeaderError would fall into 400.
		if maybeForwardLeader(c, err) {
			return
		}
		status := http.StatusBadRequest
		switch err.Error() {
		case "task not found":
			status = http.StatusNotFound
		case "not-owner":
			status = http.StatusForbidden
		case "not-in-progress":
			status = http.StatusConflict
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, rec)
}
