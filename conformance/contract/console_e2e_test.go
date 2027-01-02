package contract

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// TestConsoleIsThereOnlyWhenItIsTurnedOn: a server has nothing below /console unless its
// configuration says so. Then everybody gets the page with its files, because a browser
// has no token yet when it asks for them.
func TestConsoleIsThereOnlyWhenItIsTurnedOn(t *testing.T) {
	t.Parallel()
	const script = "/console/static/x/console.js"
	off := suite.New(t)
	for _, path := range []string{"/console", "/console/", "/console/queues", script} {
		for _, token := range []string{"", off.AdminToken("t1")} {
			off.Expect(off.Call(http.MethodGet, path, token, nil), http.StatusNotFound, "not_found", "GET "+path+" of a server without the console")
		}
	}

	on := suite.With(t, func(cfg *node.Settings) { cfg.Console.Enabled = true })
	page := on.Call(http.MethodGet, "/console", "", nil)
	on.Expect(page, http.StatusOK, "", "the page")
	files := regexp.MustCompile(`"(static/[^"]+)"`).FindAllStringSubmatch(page.Raw, -1)
	if len(files) != 3 || !strings.HasPrefix(page.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /console = %v with the files %q, want a page with three", page.Header, files)
	}
	for _, file := range files {
		on.Expect(on.Call(http.MethodGet, "/console/"+file[1], "", nil), http.StatusOK, "", file[1])
	}

	// It takes nothing away from the API, whose routes answer as before.
	on.Expect(on.Call(http.MethodGet, "/v1/codeq/admin/queues", "", nil), http.StatusUnauthorized, "", "the queues without a token")
	on.Expect(on.Call(http.MethodPost, "/console/", on.AdminToken("t1"), map[string]any{}), http.StatusNotFound, "not_found", "a request that would change something")
}
