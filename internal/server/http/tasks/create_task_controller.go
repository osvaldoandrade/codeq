package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type createTaskController struct{ svc taskCreator }

// NewCreateTaskController serves POST /tasks: a producer creates one task.
func NewCreateTaskController(svc taskCreator) *createTaskController {
	return &createTaskController{svc}
}

type createReq struct {
	Command     domain.Command  `json:"command" binding:"required"`
	Payload     json.RawMessage `json:"payload" binding:"required"`
	Priority    int             `json:"priority"`
	Webhook     string          `json:"webhook,omitempty"`
	MaxAttempts int             `json:"maxAttempts,omitempty"`
	Idempotency string          `json:"idempotencyKey,omitempty"`
	RunAt       string          `json:"runAt,omitempty"`
	DelaySecs   int             `json:"delaySeconds,omitempty"`
	ExpiresAt   string          `json:"expiresAt,omitempty"`
	// MaxDeferrals bounds how often the task may be given back unused
	// (ADR 0016). Zero means the default of the server.
	MaxDeferrals int `json:"maxDeferrals,omitempty"`
	// Deduplication collapses this create into a waiting task of the same
	// tenant, command and key (ADR 0004).
	Deduplication string `json:"deduplicationKey,omitempty"`
	// TaskID is the ID the client chose (ADR 0008). Exclusive with
	// Idempotency and Deduplication.
	TaskID string `json:"taskId,omitempty"`
	// ConcurrencyKey is what the task has in common with other tasks of its
	// command, of which only so many may be in progress at once (ADR 0021):
	// ConcurrencyLimit, or what the topic says when that is zero.
	ConcurrencyKey   string `json:"concurrencyKey,omitempty"`
	ConcurrencyLimit int    `json:"concurrencyLimit,omitempty"`
	// Metadata is stored and returned with the task; the bounds are those of
	// domain.ValidateMetadata.
	Metadata map[string]string `json:"metadata,omitempty"`
	// TraceParent and TraceState are the W3C trace context the task belongs
	// to. They win over the traceparent and tracestate headers of the request.
	TraceParent string `json:"traceParent,omitempty"`
	TraceState  string `json:"traceState,omitempty"`
}

func (h *createTaskController) Handle(c *gin.Context) {
	var req createReq
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, apierror.Body(err))
		return
	}
	if bytes.Equal(bytes.TrimSpace(req.Payload), []byte(nullPayload)) {
		respondError(c, errPayloadRequired)
		return
	}
	scope, _ := middleware.GetBindingScope(c)
	if scope != nil {
		if refusal, reason := publishDenial(scope, req.Command, req.Webhook); refusal != nil {
			middleware.DenyBinding(c, scope, refusal, reason)
			return
		}
	}
	// A reserved cf- command needs a grant that names it; the wildcard and
	// codeq:admin never create one (CFP-122 contracts §8).
	if !middleware.ProducerCommandGrant(c).MayCreate(req.Command) {
		middleware.DenyReservedCreate(c, req.Command)
		return
	}
	task, err := createTask(c.Request.Context(), c, h.svc, scope, req)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, task)
}

// runAt checks when the client wants the task to become claimable and returns
// the absolute time, or zero when the request gives none.
func (r createReq) runAt() (time.Time, error) {
	if r.DelaySecs < 0 {
		return time.Time{}, errInvalidDelay
	}
	if r.RunAt == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339, r.RunAt)
	if err != nil {
		return time.Time{}, errInvalidRunAt
	}
	return at, nil
}

// checked returns the payload of a create request as it is stored and the
// time of its first run, or what is wrong with the request.
func (r createReq) checked() (payloadJSON string, runAt time.Time, err error) {
	if !domain.ValidCommand(r.Command) {
		return "", time.Time{}, domain.ErrInvalidCommand
	}
	if !validIdempotencyKey(r.Idempotency) {
		return "", time.Time{}, errInvalidIdempotency
	}
	if payloadJSON, err = canonicalPayload(r.Payload); err != nil {
		return "", time.Time{}, err
	}
	if payloadJSON == nullPayload && r.ExpiresAt != "" {
		return "", time.Time{}, errPayloadRequired
	}
	runAt, err = r.runAt()
	return payloadJSON, runAt, err
}

// createTask creates the task of one create request, alone or in a batch. The
// caller has authorized its command. The tenant always comes from the token.
func createTask(ctx context.Context, c *gin.Context, svc taskCreator, scope *authclaims.BindingScope, req createReq) (*domain.Task, error) {
	payloadJSON, runAt, err := req.checked()
	if err != nil {
		return nil, err
	}
	ctx, err = createExpiryContext(ctx, req.ExpiresAt)
	if err != nil {
		return nil, err
	}
	ctx = domain.WithMaxDeferrals(ctx, req.MaxDeferrals)
	ctx = domain.WithTaskMetadata(ctx, req.Metadata)
	ctx = domain.WithConcurrency(ctx, req.ConcurrencyKey, req.ConcurrencyLimit)
	ctx = tracing.ContextWithRemoteParent(ctx, req.TraceParent, req.TraceState)

	tenantID := middleware.GetTenantID(c)
	idempotencyKey := storageIdempotencyKey(scope, tenantID, req.Idempotency)
	task, err := svc.CreateTask(ctx, req.Command, payloadJSON, req.Priority, req.Webhook, req.MaxAttempts, idempotencyKey, req.Deduplication, req.TaskID, runAt, req.DelaySecs, tenantID)
	if err == nil && !bindingMayReplay(scope, task) {
		err = domain.ErrIdempotencyConflict
	}
	if errors.Is(err, domain.ErrIdempotencyConflict) {
		recordIdempotencyConflict(c, tenantID)
	}
	if err != nil {
		return nil, err
	}
	return task, nil
}
