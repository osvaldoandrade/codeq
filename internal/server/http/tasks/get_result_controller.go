package tasks

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// maxLongPollSeconds caps `?waitSeconds=` to keep connection budgets
	// predictable. Producers that want to wait longer should retry.
	maxLongPollSeconds = 60
	// longPollInterval is how often the controller re-checks the result
	// while waiting. Pebble's `Get` is a memtable/L0 lookup so 100 ms is
	// effectively free; tighter intervals add CPU without changing
	// perceived latency.
	longPollInterval = 100 * time.Millisecond

	keyTask   = "task"
	keyResult = "result"
)

type getResultController struct{ svc services.ResultsService }

func NewGetResultController(s services.ResultsService) *getResultController {
	return &getResultController{svc: s}
}

// Handle returns the stored result for a task: 404 task_not_found for an
// unknown task and 404 not_found for one without a result. With
// `?waitSeconds=N` the request is held open until either the result becomes
// available or the deadline elapses (long-poll). Without the query param the
// behavior is the original fire-and-return.
func (h *getResultController) Handle(c *gin.Context) {
	id := c.Param("id")
	wait := parseWaitSeconds(c.Query("waitSeconds"))

	result, err := h.visibleResult(c, id)
	if wait > 0 && errors.Is(err, domain.ErrNotFound) {
		// The task exists and may still get its result. For every other
		// error no amount of waiting helps.
		h.longPoll(c, id, wait)
		return
	}
	respondResult(c, result, err)
}

// respondResult answers with the result, or with the reason there is none.
func respondResult(c *gin.Context, result gin.H, err error) {
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

func (h *getResultController) longPoll(c *gin.Context, id string, wait int) {
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(longPollInterval)
	defer tick.Stop()

	for {
		select {
		case <-c.Request.Context().Done():
			// Client gave up; nothing left to send.
			return
		case <-deadline.C:
			result, err := h.visibleResult(c, id)
			respondResult(c, result, err)
			return
		case <-tick.C:
			result, err := h.visibleResult(c, id)
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			respondResult(c, result, err)
			return
		}
	}
}

// visibleResult reads a task and its result for the caller. A task the token
// may not read (or a result without its task) is an unknown task, whether or
// not it has a result. It is answered at once, without long-polling, so
// neither the body nor the latency reveals that it exists.
func (h *getResultController) visibleResult(c *gin.Context, id string) (gin.H, error) {
	rec, task, err := h.svc.Get(c.Request.Context(), id)
	if (task != nil || err == nil) && !taskVisible(c, task) {
		return nil, domain.ErrTaskNotFound
	}
	if err != nil {
		return nil, err
	}
	return gin.H{keyTask: task, keyResult: rec}, nil
}

func parseWaitSeconds(raw string) int {
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	if n > maxLongPollSeconds {
		return maxLongPollSeconds
	}
	return n
}
