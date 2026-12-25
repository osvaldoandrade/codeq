package tasks

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/upcoming"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const maxBatchCreateSize = 100

type batchCreateTaskController struct{ svc taskCreator }

// NewBatchCreateTaskController serves POST /tasks/batch: one producer creates several tasks.
func NewBatchCreateTaskController(svc taskCreator) *batchCreateTaskController {
	return &batchCreateTaskController{svc}
}

type batchCreateReq struct {
	Tasks []createReq `json:"tasks" binding:"required,min=1"`
}

type batchCreateResult struct {
	Task  *domain.Task `json:"task,omitempty"`
	Error string       `json:"error,omitempty"`
}

func (h *batchCreateTaskController) Handle(c *gin.Context) {
	var req batchCreateReq
	size, err := bindJSON(c, &req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if len(req.Tasks) > maxBatchCreateSize {
		c.JSON(http.StatusBadRequest, gin.H{"error": "batch size exceeds maximum of 100"})
		return
	}
	if denyBindingBatch(c, req.Tasks) || denyReservedBatch(c, req.Tasks) {
		return
	}
	scope, _ := middleware.GetBindingScope(c)

	tenantID := ""
	if v, ok := c.Get("tenantID"); ok {
		if tid, ok := v.(string); ok {
			tenantID = tid
		}
	}

	middleware.WarnUpcoming(c, upcoming.BodyTooLarge(size))
	results := make([]batchCreateResult, len(req.Tasks))
	for i, t := range req.Tasks {
		payloadJSON, err := canonicalPayload(t.Payload, t.ExpiresAt != "")
		if err != nil {
			results[i] = batchCreateResult{Error: err.Error()}
			continue
		}

		var runAt time.Time
		if t.RunAt != "" {
			parsed, err := time.Parse(time.RFC3339, t.RunAt)
			if err != nil {
				results[i] = batchCreateResult{Error: "invalid 'runAt' (use RFC3339)"}
				continue
			}
			runAt = parsed
		}
		if t.DelaySecs < 0 {
			results[i] = batchCreateResult{Error: "invalid 'delaySeconds' (must be >= 0)"}
			continue
		}
		if !validIdempotencyKey(t.Idempotency) {
			results[i] = batchCreateResult{Error: errInvalidIdempotency}
			continue
		}

		idempotencyKey := storageIdempotencyKey(scope, tenantID, t.Idempotency)
		ctx, err := createExpiryContext(c.Request.Context(), t.ExpiresAt)
		if err != nil {
			results[i] = batchCreateResult{Error: err.Error()}
			continue
		}
		middleware.WarnUpcoming(c, upcoming.CommandInvalid(t.Command), upcoming.DelayTooLong(t.DelaySecs, runAt))
		task, err := h.svc.CreateTask(ctx, t.Command, payloadJSON, t.Priority, t.Webhook, t.MaxAttempts, idempotencyKey, t.Deduplication, t.TaskID, runAt, t.DelaySecs, tenantID)
		if errors.Is(err, domain.ErrTaskIDConflict) {
			results[i] = batchCreateResult{Error: domain.ErrTaskIDConflict.Error()}
			continue
		}
		if errors.Is(err, domain.ErrStorageCapacity) {
			results[i] = batchCreateResult{Error: domain.StorageCapacityCode}
			continue
		}
		if errors.Is(err, domain.ErrIdempotencyConflict) || (err == nil && !bindingMayReplay(scope, task)) {
			// Per-item 409 equivalent: the stable code and never the task.
			recordIdempotencyConflict(c, tenantID)
			results[i] = batchCreateResult{Error: codeIdempotencyConflict}
			continue
		}
		if err != nil {
			results[i] = batchCreateResult{Error: err.Error()}
			continue
		}
		results[i] = batchCreateResult{Task: task}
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
		if code, reason := publishDenial(scope, t.Command, t.Webhook); code != "" {
			middleware.DenyBinding(c, scope, http.StatusForbidden, code, reason, gin.H{"index": i})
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
