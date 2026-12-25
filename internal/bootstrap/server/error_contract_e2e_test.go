package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// expectDocumentedError holds an answer that is no success to the error
// contract (docs/errors.md): a code whose status is the one answered, and a
// message. The end-to-end suites pass every answer they get through it.
func expectDocumentedError(t *testing.T, status int, body map[string]any, raw, label string) {
	t.Helper()
	if status < http.StatusBadRequest {
		return
	}
	code, _ := body["error"].(string)
	message, _ := body["message"].(string)
	if !slices.Contains(domain.ErrorCodes(), code) || apierror.Status(code) != status || message == "" {
		t.Fatalf("%s: %d %s is no documented error: want a code of that status and a message", label, status, raw)
	}
}

// TestUnknownRouteAndPanicAnswerWithACode: the answers no handler writes, for
// a path the API does not have and for a handler that panics, keep the shape
// of every other error.
func TestUnknownRouteAndPanicAnswerWithACode(t *testing.T) {
	engine := (&pebbleRuntime{cfg: &config.Config{}, logger: slog.New(slog.DiscardHandler)}).httpEngine()
	engine.GET("/panics", func(*gin.Context) { panic("secret detail") })
	engine.GET("/panics-late", func(c *gin.Context) {
		c.String(http.StatusOK, "written")
		panic("secret detail")
	})
	for _, tc := range []struct {
		method, path string
		status       int
		body         string
	}{
		{http.MethodGet, "/v1/codeq/no-such-route", http.StatusNotFound, `{"error":"not_found","message":"no such route"}`},
		{http.MethodPost, "/panics", http.StatusNotFound, `{"error":"not_found","message":"no such route"}`},
		{http.MethodGet, "/panics", http.StatusInternalServerError, `{"error":"internal","message":"the server failed to handle the request"}`},
		{http.MethodGet, "/panics-late", http.StatusOK, "written"},
	} {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, http.NoBody))
		if rec.Code != tc.status || rec.Body.String() != tc.body {
			t.Errorf("%s %s: %d %s, want %d %s", tc.method, tc.path, rec.Code, rec.Body.String(), tc.status, tc.body)
		}
	}
}
