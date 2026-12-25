package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/upcoming"
)

// TestWarnUpcomingNamesTheRequest: the line goes to the server's logger and
// names the route template, never the path, and the tenant of the token.
func TestWarnUpcomingNamesTheRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var logs bytes.Buffer
	tenant := "tenant-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	engine := gin.New()
	engine.Use(LoggerMiddleware(slog.New(slog.NewJSONHandler(&logs, nil))))
	engine.POST("/tasks/:id/heartbeat", func(c *gin.Context) {
		c.Set("tenantID", tenant)
		WarnUpcoming(c, upcoming.BodyTooLarge(100), upcoming.LeaseTooLong(50000))
		c.Status(http.StatusOK)
	})
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks/task-1/heartbeat", nil))

	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("want one log line, got %q: %v", logs.String(), err)
	}
	if rec.Code != http.StatusOK || line["kind"] != upcoming.KindLease || line["value"] != "50000 seconds" ||
		line["route"] != "/tasks/:id/heartbeat" || line["tenantId"] != tenant {
		t.Fatalf("status %d, line %s", rec.Code, logs.String())
	}
}
