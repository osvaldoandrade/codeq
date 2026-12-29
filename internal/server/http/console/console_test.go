package console

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// everyRoute has the routes that all views need.
func everyRoute() gin.RoutesInfo {
	routes := gin.RoutesInfo{}
	for _, v := range allViews() {
		method, path, _ := strings.Cut(v.route, " ")
		routes = append(routes, gin.RouteInfo{Method: method, Path: path})
	}
	return routes
}

func serving(t *testing.T, routes gin.RoutesInfo) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	New("1.2.3 <dev>", routes).Register(engine)
	return engine
}

func ask(engine *gin.Engine, method, target string, header ...string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(header); i += 2 {
		request.Header.Set(header[i], header[i+1])
	}
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	return response
}

var assetInPage = regexp.MustCompile(`(?:src|href)="(static/[^"]+)"`)

func assets(t *testing.T, page string) []string {
	t.Helper()
	var found []string
	for _, match := range assetInPage.FindAllStringSubmatch(page, -1) {
		found = append(found, "/console/"+match[1])
	}
	if len(found) != 3 {
		t.Fatalf("the page asks for %q; want a script, a style sheet and an icon", found)
	}
	return found
}

func TestThePageAndItsFiles(t *testing.T) {
	t.Parallel()
	engine := serving(t, everyRoute())
	page := ask(engine, http.MethodGet, "/console/")
	if page.Code != http.StatusOK || page.Header().Get("Content-Type") != typeHTML || page.Header().Get(headerCache) != "no-cache" {
		t.Fatalf("GET /console/ = %d %v", page.Code, page.Header())
	}
	if !strings.Contains(page.Body.String(), "codeQ 1.2.3 &lt;dev&gt;") {
		t.Error("the page does not name the build, escaped")
	}
	types := map[string]string{".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml"}
	for _, asset := range assets(t, page.Body.String()) {
		file := ask(engine, http.MethodGet, asset)
		if file.Code != http.StatusOK || file.Body.Len() == 0 || file.Header().Get("Content-Type") != types[path.Ext(asset)] {
			t.Errorf("GET %s = %d %v, %d bytes", asset, file.Code, file.Header(), file.Body.Len())
		}
		if got := file.Header().Get(headerCache); got != "public, max-age=31536000, immutable" {
			t.Errorf("GET %s: Cache-Control %q; its address changes with its content, so a browser may keep it", asset, got)
		}
	}
	// The address of a view gives the same page: the script shows the view.
	for _, v := range allViews() {
		if view := ask(engine, http.MethodGet, "/console/"+v.Path+"?name=a%2Fb"); view.Code != http.StatusOK || view.Body.String() != page.Body.String() {
			t.Errorf("GET /console/%s = %d, and not the page", v.Path, view.Code)
		}
	}
}

func TestEveryAnswerHasTheSecurityHeaders(t *testing.T) {
	t.Parallel()
	engine := serving(t, everyRoute())
	asset := assets(t, ask(engine, http.MethodGet, "/console/").Body.String())[0]
	for _, target := range []string{"/console", "/console/", "/console/queues", "/console/nothing", "/console/a/b", "/console/static/x/y", asset} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			header := ask(engine, method, target).Header()
			for name, want := range map[string]string{
				"Content-Security-Policy": "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; " +
					"trusted-types 'none'; require-trusted-types-for 'script'",
				"X-Content-Type-Options": "nosniff",
				"Referrer-Policy":        "no-referrer",
			} {
				if got := header.Get(name); got != want {
					t.Errorf("%s %s: %s is %q, want %q", method, target, name, got, want)
				}
			}
			if got := header.Values("Set-Cookie"); len(got) > 0 {
				t.Errorf("%s %s sets the cookies %q; the console has none", method, target, got)
			}
		}
	}
}

func TestAddressesThatAreNotThePage(t *testing.T) {
	t.Parallel()
	engine := serving(t, everyRoute())
	page := ask(engine, http.MethodGet, "/console/")
	script := assets(t, page.Body.String())[2]

	// Relative, so that it is right below the path prefix of a proxy too.
	if r := ask(engine, http.MethodGet, "/console"); r.Code != http.StatusFound || r.Header().Get("Location") != "console/" {
		t.Errorf("GET /console = %d to %q, want 302 to console/", r.Code, r.Header().Get("Location"))
	}
	if r := ask(engine, http.MethodGet, "/console/no-such-view"); r.Code != http.StatusNotFound || r.Body.String() != page.Body.String() {
		t.Errorf("an unknown view = %d; want 404 with the page, which says so", r.Code)
	}
	for _, target := range []string{"/console/queues/", "/console/a/b", "/console/static/", "/console/static/console.js", "/console/static/x/main.js", script + "/more"} {
		if r := ask(engine, http.MethodGet, target); r.Code != http.StatusNotFound || !strings.Contains(r.Body.String(), `"error":"not_found"`) {
			t.Errorf("GET %s = %d %s, want 404 not_found", target, r.Code, r.Body.String())
		}
	}

	// While a cluster is upgraded, the page of one version asks a server of the
	// other one.
	other := "/console/static/0123456789abcdef/" + path.Base(script)
	if r := ask(engine, http.MethodGet, other); r.Code != http.StatusOK || r.Header().Get(headerCache) != "no-store" || r.Body.String() != ask(engine, http.MethodGet, script).Body.String() {
		t.Errorf("GET %s = %d %v; want the file there is, which nobody may keep", other, r.Code, r.Header())
	}
}

func TestABrowserAsksWhetherItsCopyIsStillGood(t *testing.T) {
	t.Parallel()
	engine := serving(t, everyRoute())
	first := ask(engine, http.MethodGet, "/console/queues")
	tag := first.Header().Get(headerTag)
	if r := ask(engine, http.MethodGet, "/console/queues", "If-None-Match", tag); tag == "" || r.Code != http.StatusNotModified || r.Body.Len() != 0 {
		t.Errorf("with If-None-Match %s: %d and %d bytes, want 304 and none", tag, r.Code, r.Body.Len())
	}
	if r := ask(engine, http.MethodGet, "/console/queues", "If-None-Match", `"another"`); r.Code != http.StatusOK {
		t.Errorf("with another tag: %d, want 200", r.Code)
	}
	if r := ask(engine, http.MethodHead, "/console/queues"); r.Code != http.StatusOK || r.Body.Len() != 0 {
		t.Errorf("HEAD = %d and %d bytes, want 200 and none", r.Code, r.Body.Len())
	}
}

func TestAViewWhoseRouteIsMissingIsNotOffered(t *testing.T) {
	t.Parallel()
	routes := gin.RoutesInfo{
		{Method: http.MethodGet, Path: "/v1/codeq/admin/queues"},
		{Method: http.MethodPut, Path: "/v1/codeq/admin/topics/:topicName"},
	}
	engine := serving(t, routes)
	page := ask(engine, http.MethodGet, "/console/").Body.String()
	if !strings.Contains(page, `<a href="queues" data-scope="codeq:queues:read" hidden>Queues</a>`) {
		t.Errorf("the page does not offer the queues:\n%s", page)
	}
	for _, view := range []string{"tasks", "dead-letters", "schedules", "topics"} {
		if strings.Contains(page, `href="`+view+`"`) {
			t.Errorf("the page offers %s, whose route the server does not have", view)
		}
		if r := ask(engine, http.MethodGet, "/console/"+view); r.Code != http.StatusNotFound {
			t.Errorf("GET /console/%s = %d, want 404", view, r.Code)
		}
	}
}

func TestABrokenFileIsFoundWhenTheConsoleIsMade(t *testing.T) {
	t.Parallel()
	whole := func() fstest.MapFS {
		files := fstest.MapFS{}
		for name, content := range map[string]string{
			"page.html.tmpl":     `<script src="{{asset "console.js"}}"></script>`,
			"static/console.css": "a {}", "static/favicon.svg": "<svg/>", "script/main.js": "start();",
		} {
			files[name] = &fstest.MapFile{Data: []byte(content)}
		}
		return files
	}
	if _, err := build(whole(), "dev", nil); err != nil {
		t.Fatalf("whole files: %v", err)
	}
	for name, spoil := range map[string]func(fstest.MapFS){
		"no style sheet":                        func(f fstest.MapFS) { delete(f, "static/console.css") },
		"no icon":                               func(f fstest.MapFS) { delete(f, "static/favicon.svg") },
		"no script":                             func(f fstest.MapFS) { delete(f, "script/main.js") },
		"no page":                               func(f fstest.MapFS) { delete(f, "page.html.tmpl") },
		"a page that asks for a file too much":  func(f fstest.MapFS) { f["page.html.tmpl"].Data = []byte(`{{asset "jquery.js"}}`) },
		"a page that is no template":            func(f fstest.MapFS) { f["page.html.tmpl"].Data = []byte(`{{`) },
		"a script that imports what is not one": func(f fstest.MapFS) { f["script/main.js"].Data = []byte("import { a } from './b.js';\n") },
	} {
		files := whole()
		spoil(files)
		if console, err := build(files, "dev", nil); err == nil {
			t.Errorf("%s: made %v without an error", name, console.views)
		}
	}
}

// embeddedFiles returns the content of every file of the console by its name.
func embeddedFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(embedded, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := fs.ReadFile(embedded, name)
		files[name] = string(content)
		return err
	})
	if err != nil || len(files) < 10 {
		t.Fatalf("embedded files: %d, %v", len(files), err)
	}
	return files
}

// The policy forbids inline scripts and other origins, so a browser would refuse
// them. This finds them before a browser does.
func TestNoFileNeedsWhatThePolicyForbids(t *testing.T) {
	t.Parallel()
	page := ask(serving(t, everyRoute()), http.MethodGet, "/console/").Body.String()
	for what, pattern := range map[string]string{
		"an inline script":        `(?i)<script(?:\s[^>]*)?>\s*[^<\s]`,
		"an inline style":         `(?i)<style|\sstyle\s*=`,
		"an inline event handler": `(?i)\son[a-z]+\s*=`,
		"a javascript: address":   `(?i)javascript:`,
	} {
		if found := regexp.MustCompile(pattern).FindString(page); found != "" {
			t.Errorf("the page has %s: %q", what, found)
		}
	}
	// Two slashes in front of a name, with or without a scheme. A comment has a
	// space there.
	elsewhere := regexp.MustCompile(`[A-Za-z0-9+.:-]*//[A-Za-z0-9][^\s"'<>]*`)
	loads := regexp.MustCompile(`(?i)url\(|@import`)
	for name, content := range embeddedFiles(t) {
		for _, found := range elsewhere.FindAllString(content, -1) {
			// The name of the SVG format looks like an address, and nothing
			// loads it.
			if found != "http://www.w3.org/2000/svg" {
				t.Errorf("%s names %q; the console asks its own origin only", name, found)
			}
		}
		if found := loads.FindString(content); found != "" && path.Ext(name) == ".css" {
			t.Errorf("%s has %s; a style sheet of the console loads nothing", name, found)
		}
	}
}

// What a producer wrote into a task may only become the text of an element or an
// attribute that dom.js knows. These ways would make markup or a script of it.
func TestTheScriptMakesNoMarkupOfTexts(t *testing.T) {
	t.Parallel()
	forbidden := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|setHTML|document\.write|\beval\b|\bFunction\(|DOMParser|` +
		`createContextualFragment|srcdoc|setTimeout\(['"` + "`" + `]|importScripts|\bimport\(`)
	elements := regexp.MustCompile(`createElement|setAttribute`)
	for name, content := range embeddedFiles(t) {
		if !strings.HasSuffix(name, ".js") {
			continue
		}
		if found := forbidden.FindString(content); found != "" {
			t.Errorf("%s uses %s", name, found)
		}
		if found := elements.FindString(strings.ReplaceAll(content, "setAttribute('aria-", "")); found != "" && name != "script/dom.js" {
			t.Errorf("%s uses %s; elements come from h() in dom.js, which checks their attributes", name, found)
		}
	}
}

// A view the script does not know would stay hidden without a word.
func TestTheScriptKnowsEveryView(t *testing.T) {
	t.Parallel()
	known := regexp.MustCompile(`(?m)^const views = \{ (.*) \};$`).FindStringSubmatch(embeddedFiles(t)["script/main.js"])
	if known == nil {
		t.Fatal("script/main.js has no list of its views in one line")
	}
	names := map[string]bool{}
	for _, entry := range strings.Split(known[1], ", ") {
		name, _, _ := strings.Cut(entry, ":")
		names[strings.Trim(name, "'")] = true
	}
	for _, v := range allViews() {
		if !names[v.Path] {
			t.Errorf("the navigation has the view %s, which script/main.js does not know", v.Path)
		}
	}
	if len(names) != len(allViews()) {
		t.Errorf("script/main.js knows %d views and the navigation has %d", len(names), len(allViews()))
	}
}

// TestTheConsoleKnowsWhichErrorsWroteNothing holds a list in the script to the codes
// of the API. A change that a server could not carry out may have happened all the
// same, and the console says so unless docs/errors.md says that nothing was written.
// A new code has to go into one of the two lists.
func TestTheConsoleKnowsWhichErrorsWroteNothing(t *testing.T) {
	t.Parallel()
	// A node that is being added is not ready yet, and an add goes on where the
	// last one stopped.
	open := []*domain.Error{
		domain.ErrInternal, domain.ErrLeaderForwardInterrupted, domain.ErrMemberNotReady, domain.ErrPublishIncomplete, domain.ErrLeaderForwardTimeout, domain.ErrOutcomeUnknown,
	}
	list := regexp.MustCompile(`(?m)^const untouched = new Set\(\[(.*)\]\);$`).FindStringSubmatch(embeddedFiles(t)["script/api.js"])
	if list == nil {
		t.Fatal("api.js has no list of the codes that wrote nothing")
	}
	for _, code := range domain.ErrorCodes() {
		if apierror.Status(code) < http.StatusInternalServerError {
			continue
		}
		mayHaveWritten := slices.ContainsFunc(open, func(e *domain.Error) bool { return e.Code == code })
		if wroteNothing := strings.Contains(list[1], "'"+code+"'"); wroteNothing == mayHaveWritten {
			t.Errorf("%s: the script says that it wrote nothing: %t; want %t", code, wroteNothing, !mayHaveWritten)
		}
	}
}

// The filter of the view Audit offers the actions by name.
func TestTheFilterOffersEveryAction(t *testing.T) {
	t.Parallel()
	list := regexp.MustCompile(`(?s)\nconst actions = \[(.*?)\];`).FindStringSubmatch(embeddedFiles(t)["script/audit.js"])
	if list == nil {
		t.Fatal("audit.js has no list of the actions")
	}
	var offered []audit.Action
	for _, name := range regexp.MustCompile(`'([^']+)'`).FindAllStringSubmatch(list[1], -1) {
		offered = append(offered, audit.Action(name[1]))
	}
	if !slices.Equal(offered, audit.Actions()) {
		t.Errorf("the filter offers %q; want %q", offered, audit.Actions())
	}
}
