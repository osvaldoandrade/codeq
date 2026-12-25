package audit

import (
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	paramSince      = "since"
	paramUntil      = "until"
	paramAction     = "action"
	paramActor      = "actor"
	paramTarget     = "target"
	paramLimit      = "limit"
	paramCursor     = "cursor"
	paramAllTenants = "allTenants" // the middleware reads it
)

// parameters are the ones of the listing, in the order of docs/audit.md.
var parameters = []string{
	paramSince, paramUntil, paramAction, paramActor, paramTarget, paramLimit, paramCursor, paramAllTenants,
}

var (
	errInvalidQuery  = domain.ErrInvalidRequest.Withf("invalid query string (percent-encode the values)")
	errUnknownAction = domain.ErrInvalidRequest.Withf("unknown 'action' (use one of %s)", knownActions())
)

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
	query, err := queryOf(c.Request.URL.RawQuery)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	query.TenantID, query.AllTenants = middleware.GetTenantID(c), middleware.AllTenants(c)
	page, err := h.trail.List(c.Request.Context(), query)
	if err != nil {
		leaderforward.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

// queryOf reads which records a request asks for. What would silently select
// others is refused: a query that does not decode, whose bad parameter would be
// dropped, what checkParameters finds, and an action that does not exist.
func queryOf(rawQuery string) (audit.Query, error) {
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		return audit.Query{}, errInvalidQuery
	}
	if err := checkParameters(params); err != nil {
		return audit.Query{}, err
	}
	query := audit.Query{
		Action: audit.Action(params.Get(paramAction)), Actor: params.Get(paramActor), Target: params.Get(paramTarget),
		Cursor: params.Get(paramCursor),
	}
	if query.Action != "" && !slices.Contains(audit.Actions(), query.Action) {
		return audit.Query{}, errUnknownAction
	}
	if query.Since, err = timeParam(params, paramSince); err != nil {
		return audit.Query{}, err
	}
	if query.Until, err = timeParam(params, paramUntil); err != nil {
		return audit.Query{}, err
	}
	if raw := params.Get(paramLimit); raw != "" {
		if query.Limit, err = strconv.Atoi(raw); err != nil {
			return audit.Query{}, domain.ErrInvalidListLimit
		}
	}
	return query, nil
}

// checkParameters refuses a parameter that is given twice and one that the
// listing does not have, such as a misspelled filter: the answer would hold
// everybody's records and look like a filtered one.
func checkParameters(params url.Values) error {
	for _, name := range slices.Sorted(maps.Keys(params)) {
		if !slices.Contains(parameters, name) {
			return domain.ErrInvalidRequest.Withf("unknown parameter '%.64s' (use one of %s)", name, strings.Join(parameters, ", "))
		}
		if len(params[name]) > 1 {
			return domain.ErrInvalidRequest.Withf("'%s' is given more than once", name)
		}
	}
	return nil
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
