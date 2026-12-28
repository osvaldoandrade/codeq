package server

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// TestConsoleIsThereOnlyWhenItIsTurnedOn: a server has nothing below /console unless its
// configuration says so. Then everybody gets the page with its files, because a browser
// has no token yet when it asks for them.
func TestConsoleIsThereOnlyWhenItIsTurnedOn(t *testing.T) {
	const script = "/console/static/x/console.js"
	off := newBindingSuite(t)
	for _, path := range []string{"/console", "/console/", "/console/queues", script} {
		for _, token := range []string{"", off.adminToken("t1")} {
			off.expect(off.call(http.MethodGet, path, token, nil), http.StatusNotFound, "not_found", "GET "+path+" of a server without the console")
		}
	}

	on := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Console.Enabled = true })
	page := on.call(http.MethodGet, "/console", "", nil)
	on.expect(page, http.StatusOK, "", "the page")
	files := regexp.MustCompile(`"(static/[^"]+)"`).FindAllStringSubmatch(page.raw, -1)
	if len(files) != 3 || !strings.HasPrefix(page.header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /console = %v with the files %q, want a page with three", page.header, files)
	}
	for _, file := range files {
		on.expect(on.call(http.MethodGet, "/console/"+file[1], "", nil), http.StatusOK, "", file[1])
	}

	// It takes nothing away from the API, whose routes answer as before.
	on.expect(on.call(http.MethodGet, pathAdminQueues, "", nil), http.StatusUnauthorized, "", "the queues without a token")
	on.expect(on.call(http.MethodPost, "/console/", on.adminToken("t1"), map[string]any{}), http.StatusNotFound, "not_found", "a request that would change something")
}
