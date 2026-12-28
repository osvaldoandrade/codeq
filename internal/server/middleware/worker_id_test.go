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
	on, off := func() bool { return true }, func() bool { return false }
	names := func(name string) http.Header { return http.Header{HeaderWorkerID: {name}} }
	for what, tc := range map[string]struct {
		enabled func() bool
		header  http.Header
		binding bool
		want    string // "" when the request is refused
	}{
		"no name":                  {enabled: on, want: testSubject},
		"a name":                   {enabled: on, header: names(name), want: name},
		"a name with blanks":       {enabled: on, header: names(" " + name + "\t"), want: name},
		"an empty name":            {enabled: on, header: names("")},
		"a blank name":             {enabled: on, header: names(" ")},
		"a name that is too long":  {enabled: on, header: names(strings.Repeat("w", 256))},
		"a name that is not ASCII": {enabled: on, header: names("wörker")},
		"a name while it is off":   {enabled: off, header: names(name), want: testSubject},
		"an empty name, it is off": {enabled: off, header: names(""), want: testSubject},
		"a name, never on":         {header: names(name), want: testSubject},
		"a binding with a name":    {enabled: on, header: names(name), binding: true, want: testSubject},
		"a binding, empty name":    {enabled: on, header: names(""), binding: true, want: testSubject},
	} {
		got := ""
		_, engine := gin.CreateTestContext(httptest.NewRecorder())
		engine.POST("/", func(c *gin.Context) {
			c.Set("workerClaims", &auth.Claims{Subject: testSubject})
			if tc.binding {
				c.Set(bindingScopeContextKey, &authclaims.BindingScope{Subject: testSubject})
			}
		}, NameWorker(tc.enabled), func(c *gin.Context) { got, _ = GetWorkerID(c) })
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
