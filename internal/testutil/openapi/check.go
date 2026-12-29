package openapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Excluded has the routes that the document leaves out, and why. The paths are
// written as the router has them.
var Excluded = map[string]string{
	"GET /metrics": "it answers in the text format of Prometheus, which has a specification of its own",

	"GET /v1/codeq/admin/cluster/node":                betweenNodes,
	"POST /v1/codeq/admin/cluster/node/welcome":       betweenNodes,
	"POST /v1/codeq/admin/cluster/node/groups/:group": betweenNodes,
	"POST /v1/codeq/admin/cluster/node/transferred":   betweenNodes,

	"GET /console":        forABrowser,
	"HEAD /console":       forABrowser,
	"GET /console/*path":  forABrowser,
	"HEAD /console/*path": forABrowser,
}

const (
	betweenNodes = "it is the protocol between the nodes of a cluster, which can change in any release"
	forABrowser  = "it is the web console, a page with its files, which uses the API and is no part of it"
)

// excluded reports whether the document leaves out the route of a request.
func excluded(method, path string) bool {
	for route := range Excluded {
		if of, template, _ := strings.Cut(route, " "); of == method && matches(template, path) {
			return true
		}
	}
	return false
}

// Checked is a handler whose requests and answers are held to the document.
type Checked struct {
	tb   testing.TB
	doc  *Document
	next http.Handler

	mu      sync.Mutex
	seen    map[string]bool
	allowed []string
}

// Check returns a handler that passes each request on to next. It fails the test
// for an answer that does not fit the document: a status, a header, a body or a
// field that it does not describe. It also does so when next accepts a request
// that does not fit: a parameter or a field that the document does not mention,
// or a value that it refuses.
func Check(tb testing.TB, next http.Handler) *Checked {
	tb.Helper()
	return &Checked{tb: tb, doc: API(tb), next: next, seen: map[string]bool{}}
}

// Allow lets the requests of a test use these names of parameters and fields in a
// way that the document does not describe: the test wants to see what the server
// makes of them.
func (c *Checked) Allow(names ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allowed = append(c.allowed, names...)
}

// Saw reports whether an operation has answered with a status.
func (c *Checked) Saw(o *Operation, status int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen[answerOf(o, status)]
}

func answerOf(o *Operation, status int) string { return o.ID + " " + strconv.Itoa(status) }

func (c *Checked) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var sent bytes.Buffer
	if r.Body != nil && r.Body != http.NoBody {
		// A copy of what the handler reads, and no more: how much that is decides
		// when the server notices that a client has gone.
		r.Body = readCloser{io.TeeReader(r.Body, &sent), r.Body}
	}
	answer := &recorder{ResponseWriter: w, status: http.StatusOK}
	method, path, query := r.Method, r.URL.Path, r.URL.Query()
	c.next.ServeHTTP(answer, r)
	if r.Context().Err() != nil || answer.broken {
		return // nobody got this answer
	}
	if err := c.check(method, path, query, sent.Bytes(), answer); err != nil {
		c.tb.Errorf("%s %s does not fit api/openapi/codeq.v1.yaml: %v\nrequest: %.300s\nanswer: %d %.1000s", method, path, err, sent.Bytes(), answer.status, answer.body.Bytes())
	}
}

func (c *Checked) check(method, path string, query url.Values, sent []byte, answer *recorder) error {
	if excluded(method, path) {
		return nil
	}
	o := c.doc.Find(method, path)
	if o == nil {
		return c.doc.checkUnknown(method, path, answer)
	}
	c.mu.Lock()
	c.seen[answerOf(o, answer.status)] = true
	allowed := c.allowed
	c.mu.Unlock()
	err := o.CheckResponse(answer.status, answer.Header(), answer.body.Bytes())
	if answer.status < http.StatusMultipleChoices {
		err = errors.Join(err, o.checkAccepted(query, sent, answer.body.Bytes(), allowed))
	}
	return err
}

// checkAccepted returns what the document does not say about a request that the
// server has accepted. It has to allow what the server takes: whoever reads it
// would do without something otherwise.
func (o *Operation) checkAccepted(query url.Values, sent, answer []byte, allowed []string) error {
	odd := func(name string) bool { return slices.Contains(allowed, name[strings.LastIndex(name, "/")+1:]) }
	query = maps.Clone(query)
	maps.DeleteFunc(query, func(name string, _ []string) bool { return odd(name) })
	errs := append(o.checkQuery(query), unmentioned(slices.DeleteFunc(o.unmentioned(query, sent), odd)))
	if o.Request == nil {
		return errors.Join(errs...)
	}
	body, err := jsonschema.UnmarshalJSON(bytes.NewReader(sent))
	if err == nil && body == nil {
		body = map[string]any{} // the server reads null as an object without fields
	}
	fields, _ := body.(map[string]any)
	switch {
	case slices.ContainsFunc(slices.Collect(maps.Keys(fields)), odd) || refusesItem(answer):
		// The test does this on purpose, or the server has not accepted all of it.
	case err == nil:
		errs = append(errs, invalid(o.Request.Schema.Validate(withoutNulls(body))))
	case o.Request.Required:
		errs = append(errs, fmt.Errorf("the document wants a JSON value as the body of %s", o.ID))
	}
	return errors.Join(errs...)
}

// refusesItem reports whether an answer to a batch refuses one of its items. The
// others are accepted, and nothing here tells which ones.
func refusesItem(answer []byte) bool {
	var batch struct {
		Results []struct{ Error string }
	}
	_ = json.Unmarshal(answer, &batch) // an answer to something else has no items
	return slices.ContainsFunc(batch.Results, func(item struct{ Error string }) bool { return item.Error != "" })
}

// withoutNulls returns a value without the fields that are null, as the server
// reads it.
func withoutNulls(value any) any {
	switch value := value.(type) {
	case map[string]any:
		rest := map[string]any{}
		for name, member := range value {
			if member != nil {
				rest[name] = withoutNulls(member)
			}
		}
		return rest
	case []any:
		rest := make([]any, len(value))
		for i, item := range value {
			rest[i] = withoutNulls(item)
		}
		return rest
	default:
		return value
	}
}

// checkUnknown holds the answer to a request that belongs to no operation to
// what the introduction of the document says about it.
func (d *Document) checkUnknown(method, path string, answer *recorder) error {
	if known := strings.TrimSuffix(path, "/"); known != path && d.Find(method, known) != nil {
		if to := answer.Header().Get("Location"); answer.status/100 != 3 || to != known {
			return fmt.Errorf("the answer is %d with the Location %q instead of a redirect to %s", answer.status, to, known)
		}
		return nil
	}
	if answer.status != http.StatusNotFound {
		return fmt.Errorf("the document has no such operation, and the answer is %d instead of 404", answer.status)
	}
	return (&Body{Schema: d.Schemas["Error"]}).check(answer.body.Bytes())
}

type readCloser struct {
	io.Reader
	io.Closer
}

// fileKept is how much of a file a recorder keeps, enough for a message about it.
const fileKept = 1 << 10

// recorder keeps a copy of an answer. The document does not say what is in a file, so of
// one it keeps the start only. A buffer that grows with a whole backup holds up the other
// tests of the process: under the race detector it copies some ten megabytes in one go, for
// some hundred milliseconds, and timers and the garbage collector wait for that.
type recorder struct {
	http.ResponseWriter
	status  int
	started bool
	broken  bool // the client did not get all of it
	body    bytes.Buffer
}

// WriteHeader keeps the first status, as the server does.
func (r *recorder) WriteHeader(status int) {
	if !r.started {
		r.status, r.started = status, true
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(p []byte) (int, error) {
	r.started = true
	n, err := r.ResponseWriter.Write(p)
	kept := n
	if is, _, _ := mime.ParseMediaType(r.Header().Get(contentType)); is != mediaType {
		kept = min(n, max(0, fileKept-r.body.Len()))
	}
	r.body.Write(p[:kept])
	r.broken = r.broken || err != nil
	return n, err
}

// Unwrap lets an http.ResponseController reach the writer of the server.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// CheckResponse returns what is wrong with an answer, or nil when it fits.
func (o *Operation) CheckResponse(status int, header http.Header, body []byte) error {
	response := o.Responses[status]
	if response == nil {
		return fmt.Errorf("%s has no answer with the status %d", o.ID, status)
	}
	errs := checkHeaders(response.Headers, header, response.mediaType())
	switch {
	case response.Body != nil:
		errs = append(errs, response.Body.check(body))
	case response.File != "" && len(body) == 0:
		errs = append(errs, fmt.Errorf("the answer %d of %s has no body, and the document has %s", status, o.ID, response.File))
	case response.File == "" && len(body) > 0:
		errs = append(errs, fmt.Errorf("the answer %d of %s has %d bytes after the headers, and the document has no body for it", status, o.ID, len(body)))
	}
	return errors.Join(errs...)
}

// CheckDelivery returns what is wrong with a request that the server has sent to a
// webhook, or nil when it fits.
func (o *Operation) CheckDelivery(header http.Header, body []byte) error {
	headers := slices.DeleteFunc(slices.Clone(o.Parameters), func(p *Parameter) bool { return p.In != "header" })
	also := []string{"Accept-Encoding", "User-Agent"} // the client of Go sends those
	if slices.ContainsFunc(o.Security, func(kinds map[string][]string) bool { return len(kinds) > 0 }) {
		also = append(also, "Authorization") // in OpenAPI a kind of token is no parameter
	}
	errs := checkHeaders(headers, header, mediaType, also...)
	return errors.Join(append(errs, o.Request.check(body))...)
}

// checkHeaders reports each header that is missing, malformed or not described. want
// is the media type of the body, or "", and also names headers that need no mention.
func checkHeaders(headers []*Parameter, header http.Header, want string, also ...string) []error {
	var errs []error
	described := map[string]bool{"Content-Length": true, contentType: want != "", "Connection": true}
	for _, name := range also {
		described[name] = true
	}
	for _, h := range headers {
		described[http.CanonicalHeaderKey(h.Name)] = true
		if value := header.Get(h.Name); value != "" {
			errs = append(errs, h.check(value))
		} else if h.Required {
			errs = append(errs, fmt.Errorf("the header %s is missing", h.Name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(header)) {
		if !described[name] {
			errs = append(errs, fmt.Errorf("the document does not mention the header %s", name))
		}
	}
	if got, _, _ := mime.ParseMediaType(header.Get(contentType)); want != "" && got != want {
		errs = append(errs, fmt.Errorf("the content type is %q instead of %s", got, want))
	}
	return errs
}

// CheckRequest returns what is wrong with a request, or nil when it fits.
func (o *Operation) CheckRequest(query url.Values, body []byte) error {
	errs := append(o.checkQuery(query), unmentioned(o.unmentioned(query, nil)))
	switch {
	case o.Request == nil && len(body) > 0:
		errs = append(errs, fmt.Errorf("%s takes no body", o.ID))
	case o.Request != nil && (o.Request.Required || len(body) > 0):
		errs = append(errs, o.Request.check(body))
	}
	return errors.Join(errs...)
}

// checkQuery reports each parameter that is missing or malformed.
func (o *Operation) checkQuery(query url.Values) []error {
	var errs []error
	for _, p := range o.Parameters {
		switch {
		case !p.inQuery():
		case p.Explode:
			errs = append(errs, invalid(p.Schema.Validate(o.unnamed(query))))
		case query.Has(p.Name):
			errs = append(errs, p.check(query.Get(p.Name)))
		case p.Required:
			errs = append(errs, fmt.Errorf("the parameter %s is missing", p.Name))
		}
	}
	return errs
}

// unmentioned returns the parameters and the fields of a request that the
// document does not mention.
func (o *Operation) unmentioned(query url.Values, body []byte) []string {
	// A query has its parameters and nothing else.
	parameters := []*jsonschema.Schema{{AdditionalProperties: false}}
	for _, p := range o.Parameters {
		if p.inQuery() && p.Explode {
			parameters = append(parameters, p.Schema)
		}
	}
	names := unmentionedFields(parameters, o.unnamed(query), "query")
	if value, err := jsonschema.UnmarshalJSON(bytes.NewReader(body)); o.Request != nil && err == nil {
		names = append(names, unmentionedFields([]*jsonschema.Schema{o.Request.Schema}, value, "body")...)
	}
	return names
}

// unnamed returns what a query has under a name that is no parameter: the
// members of the parameter that is an exploded object, if there is one.
func (o *Operation) unnamed(query url.Values) map[string]any {
	rest := map[string]any{}
	for name := range query {
		if !slices.ContainsFunc(o.Parameters, func(p *Parameter) bool { return p.inQuery() && p.Name == name }) {
			rest[name] = query.Get(name)
		}
	}
	return rest
}

// check holds the text of a parameter or a header to its schema.
func (p *Parameter) check(text string) error {
	err := p.Schema.Validate(text)
	if value, parseErr := jsonschema.UnmarshalJSON(strings.NewReader(text)); err != nil && parseErr == nil {
		err = p.Schema.Validate(value) // a number or a boolean
	}
	if err != nil {
		return fmt.Errorf("%s: %w", p.Name, invalid(err))
	}
	return nil
}

func (b *Body) check(body []byte) error {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("the body is no JSON value: %w", err)
	}
	return CheckValue(b.Schema, value)
}
