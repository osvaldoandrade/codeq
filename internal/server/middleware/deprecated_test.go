package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

const scopeOfTheRoute = "codeq:old"

// deprecatedRoutes is an engine with a group of deprecated routes, whose first
// use logger hears of, and one route next to it.
func deprecatedRoutes(t *testing.T, logger *slog.Logger) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	worker := func(scope string) *auth.Claims {
		return &auth.Claims{Subject: "w", EventTypes: []string{"*"}, Scopes: []string{scope}, Raw: map[string]any{testClaimTID: mwTenant}}
	}
	engine := gin.New()
	engine.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }), RequestIDMiddleware())
	// The date and the address of the examples in RFC 9745.
	old := engine.Group("/old",
		Deprecated(time.Date(2023, time.June, 30, 23, 59, 59, 0, time.UTC), "https://developer.example.com/deprecation"),
		WorkerAuthMiddleware(fakeValidator{"x": worker(scopeOfTheRoute), "other": worker("codeq:other")}, nil),
		RequireWorkerScope(scopeOfTheRoute), WarnFirstUse(logger, "the route goes away"))
	serve := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	old.POST("", serve)
	old.POST("/:id/renew", serve)
	old.POST("/:id/fail", func(*gin.Context) { panic("broken") })
	engine.POST("/new", serve)
	return engine
}

func post(engine *gin.Engine, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"callbackUrl":"https://worker.example.com/from-the-body"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Request-Id", strings.Repeat("r", maxLoggedRequestID+1))
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

// TestDeprecatedMarksEveryAnswer: the headers have the form that RFC 9745 gives
// them, on a success, on a refusal and on a failure, and no other route has them.
func TestDeprecatedMarksEveryAnswer(t *testing.T) {
	engine := deprecatedRoutes(t, slog.New(slog.DiscardHandler))
	for _, tc := range []struct {
		name, path, token string
		status            int
	}{
		{"served", "/old", "x", http.StatusNoContent},
		{"without a valid token", "/old", "unknown", http.StatusUnauthorized},
		{"without the scope", "/old", "other", http.StatusForbidden},
		{"failed", "/old/7/fail", "x", http.StatusInternalServerError},
	} {
		rec := post(engine, tc.path, tc.token)
		since, links := rec.Header().Values("Deprecation"), rec.Header().Values("Link")
		if rec.Code != tc.status || !slices.Equal(since, []string{"@1688169599"}) ||
			!slices.Equal(links, []string{`<https://developer.example.com/deprecation>; rel="deprecation"; type="text/html"`}) {
			t.Errorf("%s: status %d, Deprecation %q, Link %q; want %d and the headers of the route", tc.name, rec.Code, since, links, tc.status)
		}
	}
	if rec := post(engine, "/new", "x"); rec.Code != http.StatusNoContent || rec.Header().Get("Deprecation") != "" || rec.Header().Get("Link") != "" {
		t.Errorf("a route next to it: status %d, headers %v", rec.Code, rec.Header())
	}
}

// TestWarnFirstUseLogsOneLine: a refused request is no use of the route. Of the
// requests that are served at the same time one is logged, and none after them,
// on the other route either. The line has nothing of what the caller sent but
// the ID of the request, which is cut to a bounded length.
func TestWarnFirstUseLogsOneLine(t *testing.T) {
	var log bytes.Buffer
	engine := deprecatedRoutes(t, slog.New(slog.NewJSONHandler(&log, nil)))
	for _, token := range []string{"unknown", "other"} {
		if rec := post(engine, "/old", token); rec.Code < http.StatusBadRequest || log.Len() != 0 {
			t.Fatalf("token %q: status %d, log %q; want a refusal and no line", token, rec.Code, &log)
		}
	}

	start := make(chan struct{})
	var requests sync.WaitGroup
	for range 32 {
		requests.Go(func() {
			<-start
			post(engine, "/old/from-the-path/renew", "x")
		})
	}
	close(start)
	requests.Wait()
	post(engine, "/old", "x")

	if lines := strings.Count(log.String(), "\n"); lines != 1 {
		t.Fatalf("logged %d lines, want one:\n%.2000s", lines, &log)
	}
	var entry map[string]any
	if err := json.Unmarshal(log.Bytes(), &entry); err != nil {
		t.Fatalf("%s: %v", &log, err)
	}
	delete(entry, slog.TimeKey)
	want := map[string]any{
		slog.LevelKey: "WARN", slog.MessageKey: "the route goes away", "event": "codeq_deprecated_route",
		"method": http.MethodPost, "route": "/old/:id/renew", "requestId": strings.Repeat("r", maxLoggedRequestID),
	}
	if !maps.Equal(entry, want) {
		t.Errorf("the line has %v, want %v and nothing else", entry, want)
	}
}
