package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// TestWhoAWorkerIs sends a request with the token of a subject and one header, and
// asks the route behind NameWorker who the worker is.
func TestWhoAWorkerIs(t *testing.T) {
	t.Parallel()
	const name = "renderer-1"
	names := func(name string) http.Header { return http.Header{HeaderWorkerID: {name}} }
	for what, tc := range map[string]struct {
		header  http.Header
		binding bool
		want    string // "" when the request is refused
	}{
		"no name":                  {want: testSubject},
		"a name":                   {header: names(name), want: name},
		"a name with blanks":       {header: names(" " + name + "\t"), want: name},
		"an empty name":            {header: names("")},
		"a blank name":             {header: names(" ")},
		"a name that is too long":  {header: names(strings.Repeat("w", 256))},
		"a name that is not ASCII": {header: names("wörker")},
		"a binding with a name":    {header: names(name), binding: true, want: testSubject},
		"a binding, empty name":    {header: names(""), binding: true, want: testSubject},
	} {
		got := ""
		_, engine := gin.CreateTestContext(httptest.NewRecorder())
		engine.POST("/", func(c *gin.Context) {
			c.Set("workerClaims", &auth.Claims{Subject: testSubject})
			if tc.binding {
				c.Set(bindingScopeContextKey, &authclaims.BindingScope{Subject: testSubject})
			}
		}, NameWorker(), func(c *gin.Context) { got, _ = GetWorkerID(c) })
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header = tc.header
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)

		status, body := http.StatusOK, ""
		if tc.want == "" {
			status, body = http.StatusBadRequest, `{"error":"invalid_request","message":"invalid header 'X-Worker-Id' (use 1 to 255 printable ASCII characters)"}`
		}
		if got != tc.want || rec.Code != status || rec.Body.String() != body {
			t.Errorf("%s: the worker is %q, and the answer %d %s; want %q and %d %s", what, got, rec.Code, rec.Body, tc.want, status, body)
		}
	}

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if got, ok := GetWorkerID(c); ok {
		t.Errorf("a request without a token is from the worker %q", got)
	}
}
