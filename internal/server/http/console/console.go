// Package console serves the web console (ADR 0027): one page with its script,
// its style sheet and its icon, all of them embedded in the binary.
//
// The page is a client of the API like any other. The browser of the user calls
// /v1/codeq with the token of the user, so what somebody may see and do is
// decided there, once, for the console as for a script. The handlers in this
// package hand out the files and neither read nor change anything.
package console

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

//go:embed page.html.tmpl static script
var embedded embed.FS

const (
	// policy is the content security policy of everything below /console. The
	// page loads from its own origin and talks to nobody else, no other page
	// may frame it, and it has no base address and no form a browser would
	// send by itself. The last two directives make the browser refuse to turn
	// a text into markup or into a script, whatever the script of the console
	// does: what a producer wrote into a task is on that page.
	policy = "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; " +
		"trusted-types 'none'; require-trusted-types-for 'script'"

	typeHTML   = "text/html; charset=utf-8"
	staticPath = "static/"

	headerCache = "Cache-Control"
	headerTag   = "ETag"
)

// errNoFile answers a path below /console/ that is no page and no file.
var errNoFile = domain.ErrNotFound.Withf("no such page or file")

// file is something the console serves under an address with its hash in it.
type file struct {
	content     []byte
	contentType string
	hash        string
}

// Console answers the requests below /console. It is made once and does not
// change.
type Console struct {
	page  file
	views map[string]bool
	files map[string]file
}

// New makes the console of a server that has the given routes. version is the
// build the page names.
//
// The files are part of the binary, so a mistake in one of them is a mistake of
// the build. New panics on it, and the tests of the package run New.
func New(version string, routes gin.RoutesInfo) *Console {
	console, err := build(embedded, version, offered(routes))
	if err != nil {
		panic(fmt.Errorf("the embedded console: %w", err))
	}
	return console
}

func build(source fs.FS, version string, views []view) (*Console, error) {
	files, err := staticFiles(source)
	if err != nil {
		return nil, err
	}
	page, err := render(source, version, views, files)
	if err != nil {
		return nil, err
	}
	console := &Console{page: page, views: make(map[string]bool, len(views)), files: files}
	for _, v := range views {
		console.views[v.Path] = true
	}
	return console, nil
}

func staticFiles(source fs.FS) (map[string]file, error) {
	style, err := fs.ReadFile(source, "static/console.css")
	if err != nil {
		return nil, err
	}
	icon, err := fs.ReadFile(source, "static/favicon.svg")
	if err != nil {
		return nil, err
	}
	modules, err := fs.Sub(source, "script")
	if err != nil {
		return nil, err
	}
	script, err := joinModules(modules, "main.js")
	if err != nil {
		return nil, err
	}
	return map[string]file{
		"console.css": hashed(style, "text/css; charset=utf-8"),
		"favicon.svg": hashed(icon, "image/svg+xml"),
		"console.js":  hashed(script, "text/javascript; charset=utf-8"),
	}, nil
}

func hashed(content []byte, contentType string) file {
	sum := sha256.Sum256(content)
	return file{content: content, contentType: contentType, hash: hex.EncodeToString(sum[:8])}
}

// render makes the page. It is the same for every view and for everybody: the
// script reads the address and shows what belongs there.
func render(source fs.FS, version string, views []view, files map[string]file) (file, error) {
	const name = "page.html.tmpl"
	parsed, err := template.New(name).Funcs(template.FuncMap{
		// asset is the address of a file. It is relative to the page, so the
		// console also works below the path prefix of a proxy.
		"asset": func(name string) (string, error) {
			f, ok := files[name]
			if !ok {
				return "", fmt.Errorf("the page asks for %s, which is not served", name)
			}
			return staticPath + f.hash + "/" + name, nil
		},
	}).ParseFS(source, name)
	if err != nil {
		return file{}, err
	}
	var page bytes.Buffer
	if err := parsed.Execute(&page, map[string]any{"Version": version, "Views": views}); err != nil {
		return file{}, err
	}
	return hashed(page.Bytes(), typeHTML), nil
}

// Register adds the routes of the console.
func (c *Console) Register(routes gin.IRoutes) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		routes.Handle(method, "/console", protect, addSlash)
		routes.Handle(method, "/console/*path", protect, c.serve)
	}
}

// protect sets the headers that every answer of the console has.
func protect(c *gin.Context) {
	c.Header("Content-Security-Policy", policy)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Referrer-Policy", "no-referrer")
}

// addSlash sends /console to /console/, where the relative addresses of the
// page lead to its files. The target is relative too, for a proxy with a path
// prefix, and the answer is not a permanent one: a browser would remember it
// after the console is turned off.
func addSlash(c *gin.Context) {
	c.Header("Location", "console/")
	c.Status(http.StatusFound)
}

func (c *Console) serve(ctx *gin.Context) {
	name := strings.TrimPrefix(ctx.Param("path"), "/")
	switch rest, static := strings.CutPrefix(name, staticPath); {
	case static:
		c.serveFile(ctx, rest)
	case strings.Contains(name, "/"):
		apierror.Write(ctx, errNoFile)
	default:
		c.servePage(ctx, name)
	}
}

// servePage answers with the page, also for a view there is none of: the page
// says so in words, and the status says it to everybody else. A browser keeps
// the page and asks each time whether it is still the one.
func (c *Console) servePage(ctx *gin.Context, view string) {
	ctx.Header(headerCache, "no-cache")
	if view != "" && !c.views[view] {
		ctx.Data(http.StatusNotFound, c.page.contentType, c.page.content)
		return
	}
	send(ctx, c.page)
}

// serveFile answers with the script, the style sheet or the icon. The address
// has the hash of the content in it, so a browser may keep the file for good.
// An address with another hash comes from the page of another version, whose
// server is behind the same load balancer. It gets the file this one has, which
// serves it better than none, and may not keep it.
func (c *Console) serveFile(ctx *gin.Context, address string) {
	hash, name, _ := strings.Cut(address, "/")
	f, ok := c.files[name]
	if !ok {
		apierror.Write(ctx, errNoFile)
		return
	}
	ctx.Header(headerCache, "no-store")
	if hash == f.hash {
		ctx.Header(headerCache, "public, max-age=31536000, immutable")
	}
	send(ctx, f)
}

func send(ctx *gin.Context, f file) {
	ctx.Header(headerTag, `"`+f.hash+`"`)
	ctx.Header("Content-Type", f.contentType)
	http.ServeContent(ctx.Writer, ctx.Request, "", time.Time{}, bytes.NewReader(f.content))
}
