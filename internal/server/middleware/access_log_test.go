package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestTheAccessLogHasOneLineForEachRequest(t *testing.T) {
	t.Parallel()
	const secret = "s3cret"
	var log bytes.Buffer
	engine := gin.New()
	engine.Use(AccessLogMiddleware(slog.New(slog.NewJSONHandler(&log, nil))), gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, _ any) {
		c.AbortWithStatus(http.StatusInternalServerError)
	}), RequestIDMiddleware())
	engine.POST("/v1/codeq/tasks/:id/result", func(c *gin.Context) {
		c.Set("tenantID", "acme")
		c.Status(http.StatusCreated)
	})
	engine.GET("/broken", func(*gin.Context) { panic(secret) })

	for _, tc := range []struct {
		method, target, id string
		want               map[string]any
	}{
		{
			http.MethodPost, "/v1/codeq/tasks/" + secret + "/result?key=" + secret, "req-1",
			map[string]any{"method": "POST", "route": "/v1/codeq/tasks/:id/result", "status": 201.0, "tenantId": "acme", "requestId": "req-1"},
		},
		{
			http.MethodGet, "/broken", "req-2",
			map[string]any{"method": "GET", "route": "/broken", "status": 500.0, "tenantId": "", "requestId": "req-2"},
		},
		{
			http.MethodGet, "/" + secret, strings.Repeat("x", 5000),
			map[string]any{"method": "GET", "route": "unmatched", "status": 404.0, "tenantId": ""},
		},
		{
			strings.Repeat("M", 5000), "/broken", "req-4",
			map[string]any{"method": strings.Repeat("M", 16), "route": "unmatched", "status": 404.0, "tenantId": "", "requestId": "req-4"},
		},
	} {
		log.Reset()
		req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(`{"payload":"`+secret+`"}`))
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("X-Request-Id", tc.id)
		answer := httptest.NewRecorder()
		engine.ServeHTTP(answer, req)

		if strings.Count(log.String(), "\n") != 1 || strings.Contains(log.String(), secret) {
			t.Fatalf("%s %s: want one line that repeats nothing of the request, got %s", tc.method[:1], tc.target, log.String())
		}
		var line map[string]any
		if err := json.Unmarshal(log.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		tc.want["msg"], tc.want["event"], tc.want["level"] = "request", "codeq_request", "INFO"
		for key, want := range tc.want {
			if line[key] != want {
				t.Errorf("%s: %s is %v, want %v", tc.target, key, line[key], want)
			}
		}
		if id := answer.Header().Get("X-Request-Id"); line["requestId"] != id || len(id) > maxRequestID {
			t.Errorf("%s: requestId is %v, and the answer has %q", tc.target, line["requestId"], id)
		}
		if took, ok := line["durationMs"].(float64); !ok || took < 0 || took > 60_000 {
			t.Errorf("%s: durationMs is %v", tc.target, line["durationMs"])
		}
	}
}
