package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// maxProgressBytes caps a progress value after compaction. Progress is
	// rewritten into the task body on every report, so it stays small.
	maxProgressBytes = 64 << 10
	// maxProgressRequestBytes caps the raw request body, leaving room for
	// whitespace that compaction removes.
	maxProgressRequestBytes = 1 << 20
)

var (
	errProgressMissing  = domain.ErrInvalidRequest.Withf("'progress' is required")
	errProgressTooLarge = domain.ErrPayloadTooLarge.Withf("the progress value is over the limit of %d bytes", maxProgressBytes)
	errOneProgressOnly  = domain.ErrInvalidRequest.Withf("invalid body: only one JSON object is allowed")
)

type progressController struct{ svc leaseHolder }

// NewProgressController handles POST /v1/codeq/tasks/:id/progress, where the
// worker holding the lease reports an arbitrary JSON progress value.
func NewProgressController(svc leaseHolder) *progressController {
	return &progressController{svc}
}

type progressReq struct {
	Progress json.RawMessage `json:"progress"`
}

// progressResp answers a progress report, which leaves the lease as it is. As in
// the answer to a heartbeat, CancelRequested is there once somebody has asked to
// cancel the task.
type progressResp struct {
	OK              bool `json:"ok"`
	CancelRequested bool `json:"cancelRequested,omitempty"`
}

// Handle stores the progress value. A body that is not exactly one
// {"progress": <JSON>} object answers 400; a value above maxProgressBytes
// after compaction answers 413. The other errors are those of a lease-holder
// operation: 404 task_not_found, 409 task_not_in_progress or 403
// not_lease_owner.
func (h *progressController) Handle(c *gin.Context) {
	taskID := c.Param("id")
	progress, err := decodeProgress(c)
	if err != nil {
		respondError(c, err)
		return
	}
	claims, ok := middleware.GetWorkerClaims(c)
	if !ok || claims == nil {
		respondError(c, domain.ErrUnauthorized)
		return
	}
	if denyUnlessBindingOwner(c, taskID, schedulerLookup(h.svc.GetTask)) {
		return
	}
	cancelRequested, err := h.svc.ReportProgress(c.Request.Context(), taskID, claims.Subject, middleware.GetTenantID(c), progress)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, progressResp{OK: true, CancelRequested: cancelRequested})
}

// decodeProgress strictly decodes a single {"progress": <JSON>} object and
// returns the compacted value. JSON null counts as missing.
func decodeProgress(c *gin.Context) (json.RawMessage, error) {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxProgressRequestBytes))
	decoder.DisallowUnknownFields()
	var req progressReq
	if err := decoder.Decode(&req); err != nil {
		return nil, apierror.Body(err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errOneProgressOnly
		}
		return nil, apierror.Body(err)
	}
	if len(req.Progress) == 0 || string(req.Progress) == "null" {
		return nil, errProgressMissing
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, req.Progress); err != nil {
		return nil, apierror.Body(err)
	}
	if compact.Len() > maxProgressBytes {
		return nil, errProgressTooLarge
	}
	return compact.Bytes(), nil
}
