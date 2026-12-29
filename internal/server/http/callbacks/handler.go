// Package callbacks shows over HTTP the callbacks that have not arrived, and has
// them delivered again.
package callbacks

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Service is the transport-owned use-case boundary.
type Service interface {
	List(ctx context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error)
	Redeliver(ctx context.Context, tenantID, eventID string) error
}

// Handler translates the use cases to HTTP.
type Handler struct {
	service Service
}

// NewHandler builds the handler of the callback routes.
func NewHandler(service Service) *Handler { return &Handler{service: service} }

// view is a callback as its tenant sees it. The webhook is shown as the task shows
// it, in full: who may list callbacks may read the task as well.
type view struct {
	ID         string         `json:"id"`
	Type       callback.Type  `json:"type"`
	State      callback.State `json:"state"`
	TaskID     string         `json:"taskId"`
	Command    domain.Command `json:"command"`
	Webhook    string         `json:"webhook"`
	OccurredAt time.Time      `json:"occurredAt"`
	// Attempts counts all attempts, also those before the callback was
	// redelivered.
	Attempts      int       `json:"attempts"`
	LastAttemptAt time.Time `json:"lastAttemptAt,omitzero"`
	LastError     string    `json:"lastError,omitempty"`
	// NextAttemptAt is when a pending callback is due.
	NextAttemptAt time.Time `json:"nextAttemptAt,omitzero"`
}

type listing struct {
	Callbacks  []view `json:"callbacks"`
	NextCursor string `json:"nextCursor,omitempty"`
}

type redelivery struct {
	ID    string         `json:"id"`
	State callback.State `json:"state"`
}

// List handles GET /admin/callbacks: one page of the callbacks of the tenant in
// one ?state=, which has to be named.
func (h *Handler) List(c *gin.Context) {
	state, err := callback.ParseState(c.Query("state"))
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	limit := 0 // the default of the service
	if raw := c.Query("limit"); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil || limit == 0 {
			leaderforward.WriteError(c, domain.ErrInvalidListLimit)
			return
		}
	}
	page, err := h.service.List(c.Request.Context(), middleware.GetTenantID(c), state, limit, c.Query("cursor"))
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	out := listing{Callbacks: make([]view, len(page.Deliveries)), NextCursor: page.NextCursor}
	for i, d := range page.Deliveries {
		out.Callbacks[i] = view{
			ID: d.ID, Type: d.Type, State: state, TaskID: d.TaskID, Command: d.Command, Webhook: d.Webhook,
			OccurredAt: d.OccurredAt, Attempts: d.Attempts, LastAttemptAt: d.LastAttemptAt, LastError: d.LastError,
		}
		if state == callback.StatePending {
			out.Callbacks[i].NextAttemptAt = d.DueAt
		}
	}
	c.JSON(http.StatusOK, out)
}

// Redeliver handles POST /admin/callbacks/:id/redeliver. It answers 202 before the
// attempt is made, and the same for a callback that is pending already.
func (h *Handler) Redeliver(c *gin.Context) {
	id := c.Param("id")
	if err := h.service.Redeliver(c.Request.Context(), middleware.GetTenantID(c), id); err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, redelivery{ID: id, State: callback.StatePending})
}
