// Package topics exposes QueueTopic administration over HTTP.
package topics

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/http/query"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	maxRequestBytes = 1 << 20

	// topicParam is the name of the topic in the path.
	topicParam = "topicName"
)

var errDeletionPolicy = domain.ErrInvalidRequest.Withf("'deletionPolicy=Delete' is required")

// Service is the transport-owned use-case boundary.
type Service interface {
	Upsert(context.Context, string, string, queuetopic.Policy) (queuetopic.Topic, bool, bool, error)
	Get(context.Context, string, string) (queuetopic.Topic, error)
	List(ctx context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error)
	Delete(context.Context, string, string) error
}

// Handler translates the topic use cases to HTTP.
type Handler struct {
	service Service
}

// NewHandler builds the topic administration handler.
func NewHandler(service Service) *Handler {
	return &Handler{service: service}
}

// Upsert handles an idempotent topic policy PUT.
func (h *Handler) Upsert(c *gin.Context) {
	var policy queuetopic.Policy
	if err := decodeBody(c, &policy); err != nil {
		leaderforward.WriteError(c, apierror.Body(err))
		return
	}

	topic, created, _, err := h.service.Upsert(c.Request.Context(), middleware.GetTenantID(c), c.Param(topicParam), policy)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, topic)
}

// Get handles a tenant-scoped topic lookup.
func (h *Handler) Get(c *gin.Context) {
	topic, err := h.service.Get(c.Request.Context(), middleware.GetTenantID(c), c.Param(topicParam))
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, topic)
}

// List handles GET of one page of the tenant's topics, in the order of their
// names.
func (h *Handler) List(c *gin.Context) {
	page, err := h.page(c)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

func (h *Handler) page(c *gin.Context) (queuetopic.Page, error) {
	limit, cursor, err := pageParams(c)
	if err != nil {
		return queuetopic.Page{}, err
	}
	return h.service.List(c.Request.Context(), middleware.GetTenantID(c), limit, cursor)
}

// pageParams reads which page of a list a request asks for. A list takes no other
// parameter.
func pageParams(c *gin.Context) (limit int, cursor string, err error) {
	params, err := query.Only(c.Request.URL.RawQuery, query.Limit, query.Cursor)
	if err != nil {
		return 0, "", err
	}
	limit, err = query.PageLimit(params)
	return limit, params.Get(query.Cursor), err
}

// Delete requires the caller to state the destructive provider policy.
func (h *Handler) Delete(c *gin.Context) {
	if c.Query("deletionPolicy") != "Delete" {
		leaderforward.WriteError(c, errDeletionPolicy)
		return
	}
	if err := h.service.Delete(c.Request.Context(), middleware.GetTenantID(c), c.Param(topicParam)); err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// decodeBody reads the body of a request: one JSON object with the fields of
// into and no other.
func decodeBody(c *gin.Context, into any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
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
