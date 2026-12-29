package audit

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/http/query"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	paramSince      = "since"
	paramUntil      = "until"
	paramAction     = "action"
	paramActor      = "actor"
	paramTarget     = "target"
	paramAllTenants = "allTenants" // the middleware reads it
)

// parameters are the ones of the listing, in the order of docs/audit.md.
var parameters = []string{
	paramSince, paramUntil, paramAction, paramActor, paramTarget, query.Limit, query.Cursor, paramAllTenants,
}

var errUnknownAction = domain.ErrInvalidRequest.Withf("unknown 'action' (use one of %s)", knownActions())

func knownActions() string {
	names := make([]string, 0, len(audit.Actions()))
	for _, action := range audit.Actions() {
		names = append(names, string(action))
	}
	return strings.Join(names, ", ")
}

// Handler lists the audit trail.
type Handler struct{ trail Trail }

// NewHandler builds the handler of the listing.
func NewHandler(trail Trail) *Handler { return &Handler{trail: trail} }

// List handles GET /admin/audit: one page of the records of the caller's
// tenant, the newest first. It covers every tenant only for a request that the
// middleware let through for all of them.
func (h *Handler) List(c *gin.Context) {
	wanted, err := queryOf(c.Request.URL.RawQuery)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	wanted.TenantID, wanted.AllTenants = middleware.GetTenantID(c), middleware.AllTenants(c)
	page, err := h.trail.List(c.Request.Context(), wanted)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

// queryOf reads which records a request asks for. What would silently select
// others is refused: what query.Only finds, and an action that does not exist.
func queryOf(rawQuery string) (audit.Query, error) {
	params, err := query.Only(rawQuery, parameters...)
	if err != nil {
		return audit.Query{}, err
	}
	wanted := audit.Query{
		Action: audit.Action(params.Get(paramAction)), Actor: params.Get(paramActor), Target: params.Get(paramTarget),
		Cursor: params.Get(query.Cursor),
	}
	if wanted.Action != "" && !slices.Contains(audit.Actions(), wanted.Action) {
		return audit.Query{}, errUnknownAction
	}
	if wanted.Since, err = timeParam(params, paramSince); err != nil {
		return audit.Query{}, err
	}
	if wanted.Until, err = timeParam(params, paramUntil); err != nil {
		return audit.Query{}, err
	}
	wanted.Limit, err = query.PageLimit(params)
	return wanted, err
}

// timeParam reads a time, or the zero time when the parameter is not given.
func timeParam(params url.Values, name string) (time.Time, error) {
	raw := params.Get(name)
	if raw == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, domain.ErrInvalidRequest.Withf("invalid '%s' (use RFC3339, and write a + in it as %%2B)", name)
	}
	return at, nil
}
