// Package schedules exposes recurring schedule administration over HTTP.
package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/http/query"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	maxRequestBytes = 1 << 20
	nameParam       = "name"
)

// Service is the transport-owned use-case boundary.
type Service interface {
	Upsert(context.Context, string, string, schedule.Spec) (schedule.Schedule, bool, error)
	Get(context.Context, string, string) (schedule.Schedule, error)
	List(context.Context, string) ([]schedule.Schedule, error)
	ListPage(ctx context.Context, tenantID string, limit int, cursor string) (schedule.Page, error)
	Delete(context.Context, string, string) error
	Run(context.Context, string, string, schedule.CommandGrant) (*domain.Task, error)
}

// Handler translates the schedule use cases to HTTP.
type Handler struct {
	service Service
}

// NewHandler builds the schedule administration handler.
func NewHandler(service Service) *Handler {
	return &Handler{service: service}
}

// Upsert handles an idempotent PUT of a schedule spec: 201 on create, 200
// on an identical replay or an update.
func (h *Handler) Upsert(c *gin.Context) {
	var spec schedule.Spec
	if err := decodeSpec(c, &spec); err != nil {
		writeError(c, apierror.Body(err))
		return
	}
	// A schedule is a deferred create: a reserved cf- command needs a grant
	// that names it, and codeq:admin is no such grant (CFP-122 contracts §8).
	if cmd := domain.Command(spec.Command); !middleware.ProducerCommandGrant(c).MayCreate(cmd) {
		middleware.DenyReservedCreate(c, cmd)
		return
	}
	sc, created, err := h.service.Upsert(c.Request.Context(), middleware.GetTenantID(c), c.Param(nameParam), spec)
	if err != nil {
		writeError(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, sc)
}

// Get handles a tenant-scoped schedule lookup.
func (h *Handler) Get(c *gin.Context) {
	sc, err := h.service.Get(c.Request.Context(), middleware.GetTenantID(c), c.Param(nameParam))
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, sc)
}

// List handles GET of the tenant's schedules, in the order of their names: one page
// for a request with a limit or a cursor, and every schedule for one with neither,
// which is what the route answered before it had pages.
func (h *Handler) List(c *gin.Context) {
	page, err := h.page(c)
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

func (h *Handler) page(c *gin.Context) (schedule.Page, error) {
	ctx, tenantID := c.Request.Context(), middleware.GetTenantID(c)
	params, err := query.Known(c.Request.URL.RawQuery, query.Limit, query.Cursor)
	if err != nil {
		return schedule.Page{}, err
	}
	cursor := params.Get(query.Cursor)
	if cursor == "" && params.Get(query.Limit) == "" {
		all, err := h.service.List(ctx, tenantID)
		return schedule.Page{Schedules: all}, err
	}
	limit, err := query.PageLimit(params)
	if err != nil {
		return schedule.Page{}, err
	}
	return h.service.ListPage(ctx, tenantID, limit, cursor)
}

// Delete removes a schedule; deleting an absent one also answers 204.
func (h *Handler) Delete(c *gin.Context) {
	if err := h.service.Delete(c.Request.Context(), middleware.GetTenantID(c), c.Param(nameParam)); err != nil {
		writeError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// Run creates one task of a schedule now and answers 202 with it, as a create
// does. Like Upsert, it needs a grant that names a reserved cf- command.
func (h *Handler) Run(c *gin.Context) {
	task, err := h.service.Run(c.Request.Context(), middleware.GetTenantID(c), c.Param(nameParam), middleware.ProducerCommandGrant(c))
	var denied *schedule.CommandDeniedError
	if errors.As(err, &denied) {
		middleware.DenyReservedCreate(c, denied.Command)
		return
	}
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, task)
}

func decodeSpec(c *gin.Context, spec *schedule.Spec) error {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(spec); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("only one JSON object is allowed")
		}
		return err
	}
	return nil
}

// writeError answers a failed request, see leaderforward.WriteError. A webhook
// that is well formed and that the operator's outbound policy does not allow
// is refused like any other field.
func writeError(c *gin.Context, err error) {
	if webhookpolicy.IsDenied(err) {
		leaderforward.WriteError(c, err, gin.H{"field": "webhook"})
		return
	}
	leaderforward.WriteError(c, err)
}
