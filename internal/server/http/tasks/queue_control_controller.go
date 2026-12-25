package tasks

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// RequireQueueControl refuses a request while queues cannot be paused, resumed
// and purged. It stands before the leader forwarding: a leader of an older
// release does not have the routes, and its 404 would say something else.
func RequireQueueControl(svc queueController) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := svc.Available(); err != nil {
			respondError(c, err)
			return
		}
		c.Next()
	}
}

// changeQueueReq is the body of a pause and of a resume. It is optional.
type changeQueueReq struct {
	Reason string `json:"reason,omitempty"`
}

// changeQueueResp is the state of the queue afterwards.
type changeQueueResp struct {
	Command domain.Command `json:"command"`
	domain.QueuePause
}

// bindQueueChange reads what a pause and a resume have in common: the queue in
// the path and the reason in the body.
func bindQueueChange(c *gin.Context) (domain.Command, string, error) {
	cmd := strings.TrimSpace(c.Param("command"))
	if cmd == "" {
		return "", "", errCommandRequired
	}
	var req changeQueueReq
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		return "", "", apierror.Body(err)
	}
	return domain.Command(cmd), req.Reason, nil
}

// ---------------- POST /admin/queues/:command/pause ----------------

type pauseQueueController struct{ svc queueController }

// NewPauseQueueController serves POST /admin/queues/:command/pause, which stops
// the claims of a queue of the caller's tenant (ADR 0020).
func NewPauseQueueController(svc queueController) *pauseQueueController {
	return &pauseQueueController{svc}
}

// Handle answers 200 with the pause. That is the first one when the queue was
// paused already.
func (h *pauseQueueController) Handle(c *gin.Context) {
	cmd, reason, err := bindQueueChange(c)
	if err != nil {
		respondError(c, err)
		return
	}
	pause, err := h.svc.Pause(c.Request.Context(), cmd, middleware.GetTenantID(c), middleware.Subject(c), reason)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, changeQueueResp{Command: cmd, QueuePause: pause})
}

// ---------------- POST /admin/queues/:command/resume ----------------

type resumeQueueController struct{ svc queueController }

// NewResumeQueueController serves POST /admin/queues/:command/resume, which lets
// the claims of a paused queue go on.
func NewResumeQueueController(svc queueController) *resumeQueueController {
	return &resumeQueueController{svc}
}

// Handle answers 200 with "paused": false, also when the queue was not paused.
func (h *resumeQueueController) Handle(c *gin.Context) {
	cmd, reason, err := bindQueueChange(c)
	if err != nil {
		respondError(c, err)
		return
	}
	if err := h.svc.Resume(c.Request.Context(), cmd, middleware.GetTenantID(c), middleware.Subject(c), reason); err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, changeQueueResp{Command: cmd})
}

// ---------------- POST /admin/queues/:command/purge ----------------

type purgeQueueController struct{ svc queueController }

// NewPurgeQueueController serves POST /admin/queues/:command/purge, which
// deletes up to ?limit= tasks that wait in one ?state= of a queue of the
// caller's tenant.
func NewPurgeQueueController(svc queueController) *purgeQueueController {
	return &purgeQueueController{svc}
}

// Handle answers 200 with {"purged": n, "remaining": bool}, or 400 for a state
// that is missing or cannot be purged and for an invalid limit. A client empties
// the state by repeating the call while remaining is true.
func (h *purgeQueueController) Handle(c *gin.Context) {
	cmd := strings.TrimSpace(c.Param("command"))
	if cmd == "" {
		respondError(c, errCommandRequired)
		return
	}
	limit := 0 // the default of the service
	if raw := c.Query(keyLimit); raw != "" {
		var err error
		// The service takes 0 for "not given". Whoever writes it means it.
		if limit, err = strconv.Atoi(raw); err != nil || limit == 0 {
			respondError(c, domain.ErrInvalidPurgeLimit)
			return
		}
	}
	out, err := h.svc.Purge(c.Request.Context(), domain.Command(cmd), middleware.GetTenantID(c), middleware.Subject(c), domain.QueueState(c.Query("state")), limit)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}
