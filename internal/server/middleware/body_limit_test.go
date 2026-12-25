package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
)

// TestLimitBody: a body at the limit reaches the handler whole. One byte more
// is payload_too_large, whether the client announced the size or not.
func TestLimitBody(t *testing.T) {
	const limit = 64
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	reached := 0
	engine.POST("/", LimitBody(limit), func(c *gin.Context) {
		reached++
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			apierror.Write(c, apierror.Body(err))
			return
		}
		c.String(http.StatusOK, "%d", len(body))
	})
	const refused = `{"error":"payload_too_large","message":"the request body is over the limit of 64 bytes"}`
	for _, tc := range []struct {
		name    string
		size    int
		chunked bool
		status  int
		body    string
		reached int
	}{
		{"empty", 0, false, http.StatusOK, "0", 1},
		{"at the limit", limit, false, http.StatusOK, "64", 1},
		{"at the limit, size not announced", limit, true, http.StatusOK, "64", 1},
		{"over the limit", limit + 1, false, http.StatusRequestEntityTooLarge, refused, 0},
		{"over the limit, size not announced", limit + 1, true, http.StatusRequestEntityTooLarge, refused, 1},
	} {
		reached = 0
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", tc.size)))
		if tc.chunked {
			request.ContentLength = -1
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, request)
		if rec.Code != tc.status || rec.Body.String() != tc.body || reached != tc.reached {
			t.Errorf("%s: %d %s, the handler ran %d times; want %d %s and %d", tc.name, rec.Code, rec.Body.String(), reached, tc.status, tc.body, tc.reached)
		}
	}
}
