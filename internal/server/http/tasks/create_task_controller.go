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
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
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
	Command domain.Command `json:"command" binding:"required"`
	taskReq
	// TaskID is the ID the client chose for the task (ADR 0008). A create may not
	// have it together with an idempotency key or a deduplication key.
	TaskID      string `json:"taskId,omitempty"`
	Idempotency string `json:"idempotencyKey,omitempty"`
	ExpiresAt   string `json:"expiresAt,omitempty"`
	// Deduplication collapses this create into a waiting task of the same
	// tenant, command and key (ADR 0004).
	Deduplication string `json:"deduplicationKey,omitempty"`
}

// taskReq is what a create and a publish both say about the new tasks.
type taskReq struct {
	Payload     json.RawMessage `json:"payload" binding:"required"`
	Priority    int             `json:"priority"`
	Webhook     string          `json:"webhook,omitempty"`
	MaxAttempts int             `json:"maxAttempts,omitempty"`
	RunAt       string          `json:"runAt,omitempty"`
	DelaySecs   int             `json:"delaySeconds,omitempty"`
	// MaxDeferrals bounds how often the task may be given back unused
	// (ADR 0016). Zero means the default of the server.
	MaxDeferrals int `json:"maxDeferrals,omitempty"`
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
	if req.withoutPayload() {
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
	task, err := createTask(c, h.svc, scope, req)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, task)
}

// withoutPayload reports whether the payload is null. A request without the field
// is refused while it is read.
func (r taskReq) withoutPayload() bool {
	return bytes.Equal(bytes.TrimSpace(r.Payload), []byte(nullPayload))
}

// runAt checks when the client wants the task to become claimable and returns
// the absolute time, or zero when the request gives none.
func (r taskReq) runAt() (time.Time, error) {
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

// createTask creates the task of one create request. The caller has authorized its
// command.
func createTask(c *gin.Context, svc taskCreator, scope *authclaims.BindingScope, req createReq) (*domain.Task, error) {
	create, err := newCreate(c.Request.Context(), c, scope, req)
	if err != nil {
		return nil, err
	}
	task, err := svc.CreateTask(create.Context, create.Command, create.Payload, create.Priority, create.Webhook, create.MaxAttempts, create.IdempotencyKey, create.DeduplicationKey, create.TaskID, create.RunAt, create.DelaySeconds, create.TenantID)
	return createdTask(c, scope, task, err)
}

// newCreate returns what a create request, alone or in a batch, asks the scheduler for,
// or what is wrong with it. The tenant always comes from the token.
func newCreate(ctx context.Context, c *gin.Context, scope *authclaims.BindingScope, req createReq) (coretask.Create, error) {
	payloadJSON, runAt, err := req.checked()
	if err != nil {
		return coretask.Create{}, err
	}
	ctx, err = createExpiryContext(ctx, req.ExpiresAt)
	if err != nil {
		return coretask.Create{}, err
	}
	ctx = coretask.WithMaxDeferrals(ctx, req.MaxDeferrals)
	ctx = coretask.WithMetadata(ctx, req.Metadata)
	ctx = coretask.WithConcurrency(ctx, req.ConcurrencyKey, req.ConcurrencyLimit)
	ctx = tracing.ContextWithRemoteParent(ctx, req.TraceParent, req.TraceState)

	tenantID := middleware.GetTenantID(c)
	return coretask.Create{
		Context: ctx, Command: req.Command, Payload: payloadJSON, Priority: req.Priority, Webhook: req.Webhook, MaxAttempts: req.MaxAttempts,
		IdempotencyKey: storageIdempotencyKey(scope, tenantID, req.Idempotency), DeduplicationKey: req.Deduplication, TaskID: req.TaskID,
		RunAt: runAt, DelaySeconds: req.DelaySecs, TenantID: tenantID,
	}, nil
}

// createdTask returns the outcome of a create as the client may know it: a binding does
// not get the task that its key has made for somebody else.
func createdTask(c *gin.Context, scope *authclaims.BindingScope, task *domain.Task, err error) (*domain.Task, error) {
	if err == nil && !bindingMayReplay(scope, task) {
		err = domain.ErrIdempotencyConflict
	}
	if errors.Is(err, domain.ErrIdempotencyConflict) {
		recordIdempotencyConflict(c, middleware.GetTenantID(c))
	}
	if err != nil {
		return nil, err
	}
	return task, nil
}
