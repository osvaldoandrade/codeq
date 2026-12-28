package tasks

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type listTasksController struct{ svc queueInspector }

// metadataParam starts the name of a query parameter that filters a listing by
// metadata: metadata.owner=billing lists the tasks whose owner is billing.
const metadataParam = "metadata."

// NewListTasksController serves GET /admin/queues/:command/tasks: one page
// of the tasks in a queue state of the caller's tenant (ADR 0005).
func NewListTasksController(svc queueInspector) *listTasksController {
	return &listTasksController{svc}
}

// Handle validates the state, metadata, limit and cursor query parameters and
// answers 200 with a domain.TaskPage, or 400 for invalid input.
func (h *listTasksController) Handle(c *gin.Context) {
	cmd := strings.TrimSpace(c.Param("command"))
	if cmd == "" {
		respondError(c, errCommandRequired)
		return
	}
	state, err := domain.ParseQueueState(c.Query("state"))
	if err != nil {
		respondError(c, err)
		return
	}
	metadata, err := metadataFilter(c.Request.URL.RawQuery)
	if err != nil {
		respondError(c, err)
		return
	}
	limit, err := limitParam(c)
	if err != nil {
		respondError(c, err)
		return
	}
	page, err := h.svc.ListTasks(c.Request.Context(), domain.Command(cmd), middleware.GetTenantID(c), state, metadata, limit, c.Query("cursor"))
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

// limitParam returns the size of the page that a listing is asked for, and 0 when
// the request leaves it to the server.
func limitParam(c *gin.Context) (int, error) {
	raw := c.Query("limit")
	if raw == "" {
		return 0, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, domain.ErrInvalidListLimit
	}
	return limit, nil
}

// metadataFilter returns the metadata that the listed tasks must carry, or nil
// when the query names none. What would silently list other tasks than the
// caller asked for is refused: a filter in a query that does not decode, whose
// bad parameter would otherwise be dropped, and a key with two values, which no
// task can have.
func metadataFilter(rawQuery string) (map[string]string, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil && strings.Contains(rawQuery, metadataParam) {
		return nil, errInvalidQuery
	}
	var filter map[string]string
	for name, values := range query {
		key, found := strings.CutPrefix(name, metadataParam)
		if !found {
			continue
		}
		if slices.ContainsFunc(values, func(value string) bool { return value != values[0] }) {
			return nil, domain.ErrInvalidRequest.Withf("'%s%.64s' has more than one value (a task has one value for each key)", metadataParam, key)
		}
		if filter == nil {
			filter = map[string]string{}
		}
		filter[key] = values[0]
	}
	return filter, nil
}
