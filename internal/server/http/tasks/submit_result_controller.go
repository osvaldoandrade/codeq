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

// submitResultReq is the body of a result. Its artifacts take the place of those in
// the request, because one can have a field that the server knows only to refuse it.
type submitResultReq struct {
	domain.SubmitResultRequest
	Artifacts []artifactReq `json:"artifacts"`
}

type artifactReq struct {
	domain.ArtifactIn
	// ContentBase64 is the content of a file. The releases before v1.0.0 stored it.
	ContentBase64 string `json:"contentBase64"`
}

// submission returns the result as the service takes it. The content of a file
// refuses the result: any other field that the server does not know is ignored, but
// here the worker would lose what it sent and not hear of it.
func (r *submitResultReq) submission() (domain.SubmitResultRequest, error) {
	submission := r.SubmitResultRequest
	for _, a := range r.Artifacts {
		if a.ContentBase64 != "" {
			return submission, domain.ErrInvalidRequest.Withf("artifact %.100q: 'contentBase64' was removed in v1.0.0 (store the file yourself and send its 'url')", a.Name)
		}
		submission.Artifacts = append(submission.Artifacts, a.ArtifactIn)
	}
	return submission, nil
}

// Handle answers 200 with the stored result, or the error of a lease-holder
// operation: 404 task_not_found, 409 task_not_in_progress or 403
// not_lease_owner.
func (h *submitResultController) Handle(c *gin.Context) {
	id := c.Param("id")
	var body submitResultReq
	if err := bindResults(c, &body); err != nil {
		respondError(c, apierror.Body(err))
		return
	}
	req, err := body.submission()
	if err != nil {
		respondError(c, err)
		return
	}
	workerID, ok := middleware.GetWorkerID(c)
	if !ok {
		respondError(c, domain.ErrUnauthorized)
		return
	}
	if denyUnlessBindingOwner(c, id, resultsLookup(h.svc.Get)) {
		return
	}
	// The body never names the lease holder or its tenant.
	req.WorkerID = workerID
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
