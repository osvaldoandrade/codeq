// Package openapi holds the HTTP API to its OpenAPI document,
// api/openapi/codeq.v1.yaml. Check looks at every request and every answer of a
// server under test and fails the test for what the document does not say.
// CheckDelivery does the same for a request that the server sends.
//
// The schemas of OpenAPI 3.1 are JSON Schema 2020-12, so a JSON Schema validator
// decides whether a value fits one. This package finds the schema that a message
// belongs to. It also reports the fields that a schema does not mention. The
// document allows them, because a client has to accept a field that a later
// release adds, but a test wants to hear of them.
package openapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// location is the address of the document for the validator, which reads
// nothing from there.
const location = "https://codeq.invalid/openapi.json"

// Every body in the document is JSON, except the answers that are a file.
const (
	contentType = "Content-Type"
	mediaType   = "application/json"
)

// What each answer of a deprecated operation has: since when it is deprecated, and where
// to read what to use instead.
const (
	headerDeprecation = "Deprecation"
	headerLink        = "Link"
)

// Document is an OpenAPI 3.1 document.
type Document struct {
	Tags       []string                      // in the order of the document
	Operations []*Operation                  // ordered by path
	Webhooks   map[string]*Operation         // what the server sends, by name and without responses
	Schemas    map[string]*jsonschema.Schema // the ones in the components, by name

	root     any
	compiler *jsonschema.Compiler
	errs     []error // what is wrong with the document
}

// Operation is what a document says about one method of one path, or about a
// webhook.
type Operation struct {
	Method      string `json:"-"` // in upper case
	Path        string `json:"-"` // with {braces} around the parameters, or the name of the webhook
	ID          string `json:"operationId"`
	Summary     string
	Description string
	Tags        []string
	Deprecated  bool
	// Security names the kinds of token and their scopes. Any entry is enough.
	Security   []map[string][]string
	Parameters []*Parameter      `json:"-"` // the ones of the path too
	Request    *Body             `json:"-"` // nil when the operation takes no body
	Responses  map[int]*Response `json:"-"` // by status
}

// Parameter is a parameter of an operation or a header of a response.
type Parameter struct {
	Name     string
	In       string
	Required bool
	Explode  bool // set for an object whose members are parameters
	Example  any
	Schema   *jsonschema.Schema `json:"-"`
}

func (p *Parameter) inQuery() bool { return p.In == "query" }

// Body is the JSON of a request or of a response.
type Body struct {
	Required bool
	Schema   *jsonschema.Schema `json:"-"`
	Examples map[string]any     `json:"-"`
}

// Response is what an operation answers with one status. It has a Body or a File,
// or nothing after its headers.
type Response struct {
	Description string
	Headers     []*Parameter `json:"-"`
	Body        *Body        `json:"-"`
	File        string       `json:"-"` // the media type of a body that is no JSON
}

// mediaType returns the type of what follows the headers, or "".
func (r *Response) mediaType() string {
	if r.Body != nil {
		return mediaType
	}
	return r.File
}

var readAPI = sync.OnceValues(func() (*Document, error) {
	data, err := os.ReadFile(shipped.Path("api", "openapi", "codeq.v1.yaml"))
	if err != nil {
		return nil, err
	}
	return Parse(data)
})

// API returns the document of the HTTP API of codeQ.
func API(tb testing.TB) *Document {
	tb.Helper()
	d, err := readAPI()
	if err != nil {
		tb.Fatalf("api/openapi/codeq.v1.yaml: %v", err)
	}
	return d
}

// Parse reads a document in YAML and compiles its schemas. It does not check
// that the rest is valid OpenAPI.
func Parse(data []byte) (*Document, error) {
	var tree any
	if err := yaml.Unmarshal(data, &tree); err != nil {
		return nil, err
	}
	// Through JSON, because the validator knows the types that JSON decodes to.
	asJSON, err := json.Marshal(tree)
	if err != nil {
		return nil, err
	}
	root, err := jsonschema.UnmarshalJSON(bytes.NewReader(asJSON))
	if err != nil {
		return nil, err
	}
	d := &Document{
		Webhooks: map[string]*Operation{}, Schemas: map[string]*jsonschema.Schema{},
		root: root, compiler: jsonschema.NewCompiler(),
	}
	d.compiler.DefaultDraft(jsonschema.Draft2020)
	d.compiler.AssertFormat()
	if err := d.compiler.AddResource(location, root); err != nil {
		return nil, err
	}
	for _, tag := range d.at("tags").items() {
		d.Tags = append(d.Tags, tag.member("name").text())
	}
	schemas := d.at("components").member("schemas")
	for _, name := range schemas.names() {
		d.Schemas[name] = schemas.member(name).schema()
	}
	paths := d.at("paths")
	for _, path := range paths.names() {
		d.addPath(path, paths.member(path))
	}
	webhooks := d.at("webhooks")
	for _, name := range webhooks.names() {
		// The answer comes from a server that is not ours, so there is nothing to
		// hold it to.
		item := webhooks.member(name)
		d.Webhooks[name] = item.member("post").operation(http.MethodPost, name, item.member("parameters"))
	}
	return d, errors.Join(d.errs...)
}

func (d *Document) addPath(path string, item node) {
	for _, method := range item.names() {
		if method == "parameters" {
			continue
		}
		at := item.member(method)
		o := at.operation(strings.ToUpper(method), path, item.member("parameters"))
		// Operations share most answers, so only the introduction of the document can
		// say that all answers of a deprecated one have these headers.
		var deprecation []*Parameter
		if o.Deprecated {
			headers := d.at("components").member("headers")
			for _, name := range []string{headerDeprecation, headerLink} {
				if !headers.member(name).exists() {
					d.fail(at, "it is deprecated, and the components have no header %s for its answers", name)
				}
				deprecation = append(deprecation, headers.header(name))
			}
		}
		responses := at.member("responses")
		for _, code := range responses.names() {
			status, err := strconv.Atoi(code)
			if err != nil {
				d.fail(responses.member(code), "the status is no number")
				continue
			}
			o.Responses[status] = responses.member(code).follow().response()
			o.Responses[status].Headers = append(o.Responses[status].Headers, deprecation...)
		}
		d.Operations = append(d.Operations, o)
	}
}

func (d *Document) fail(at node, format string, args ...any) {
	d.errs = append(d.errs, fmt.Errorf("%s: %s", at.pointer, fmt.Sprintf(format, args...)))
}

// Find returns the operation that a request belongs to, or nil when the
// document has none. Of two paths that match, it takes the one with fewer
// parameters, as the router does.
func (d *Document) Find(method, path string) *Operation {
	var found *Operation
	for _, o := range d.Operations {
		if o.Method == method && matches(o.Path, path) && (found == nil || strings.Count(o.Path, "{") < strings.Count(found.Path, "{")) {
			found = o
		}
	}
	return found
}

// matches compares a path with one that has parameters, written as in the document
// or as in the router. There a last one with a star is the rest of the path.
func matches(template, path string) bool {
	if above, _, rest := strings.Cut(template, "*"); rest {
		return strings.HasPrefix(path, above)
	}
	return slices.EqualFunc(strings.Split(template, "/"), strings.Split(path, "/"), func(want, got string) bool {
		return want == got || (strings.HasPrefix(want, "{") || strings.HasPrefix(want, ":")) && got != ""
	})
}

// node is a value of the document, and the JSON pointer to it.
type node struct {
	doc     *Document
	pointer string
	value   any
}

func (d *Document) at(name string) node {
	return node{doc: d, value: d.root}.member(name)
}

func (n node) exists() bool { return n.value != nil }

// member returns a member of an object. It does not exist when the object has
// none of that name.
func (n node) member(name string) node {
	members, _ := n.value.(map[string]any)
	return node{doc: n.doc, pointer: n.pointer + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(name), value: members[name]}
}

// names returns the names of the members of an object in alphabetical order.
func (n node) names() []string {
	members, _ := n.value.(map[string]any)
	return slices.Sorted(maps.Keys(members))
}

func (n node) items() []node {
	values, _ := n.value.([]any)
	items := make([]node, len(values))
	for i, value := range values {
		items[i] = node{doc: n.doc, pointer: n.pointer + "/" + strconv.Itoa(i), value: value}
	}
	return items
}

func (n node) text() string {
	text, _ := n.value.(string)
	return text
}

// follow returns what a reference names, and a node that is no reference as it
// is. The references between schemas are not its business: the validator
// follows those.
func (n node) follow() node {
	ref := n.member("$ref").text()
	if ref == "" {
		return n
	}
	target := node{doc: n.doc, value: n.doc.root}
	for _, name := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		target = target.member(name)
	}
	if !target.exists() {
		n.doc.fail(n, "the document has no %s", ref)
	}
	return target
}

// decode reads the members that a type names in its fields.
func (n node) decode(into any) {
	raw, err := json.Marshal(n.value)
	if err == nil {
		err = json.Unmarshal(raw, into)
	}
	if err != nil {
		n.doc.fail(n, "%v", err)
	}
}

func (n node) schema() *jsonschema.Schema {
	schema, err := n.doc.compiler.Compile(location + "#" + n.pointer)
	if err != nil {
		n.doc.fail(n, "%v", err)
	}
	return schema
}

// operation reads an operation without its responses. shared has the parameters of
// its path.
func (n node) operation(method, path string, shared node) *Operation {
	o := &Operation{Method: method, Path: path, Responses: map[int]*Response{}}
	n.decode(o)
	for _, parameter := range append(shared.items(), n.member("parameters").items()...) {
		o.Parameters = append(o.Parameters, parameter.follow().parameter())
	}
	if request := n.member("requestBody"); request.exists() {
		o.Request = request.follow().body()
	}
	return o
}

func (n node) parameter() *Parameter {
	p := &Parameter{}
	n.decode(p)
	p.Schema = n.member("schema").schema()
	return p
}

func (n node) body() *Body {
	b := &Body{Examples: map[string]any{}}
	n.decode(b)
	content := n.member("content").member(mediaType)
	b.Schema = content.member("schema").schema()
	if example := content.member("example"); example.exists() {
		b.Examples["example"] = example.value
	}
	examples := content.member("examples")
	for _, name := range examples.names() {
		b.Examples[name] = examples.member(name).member("value").value
	}
	return b
}

func (n node) response() *Response {
	r := &Response{}
	n.decode(r)
	headers := n.member("headers")
	for _, name := range headers.names() {
		r.Headers = append(r.Headers, headers.header(name))
	}
	for _, name := range n.member("content").names() {
		if name == mediaType {
			r.Body = n.body()
		} else {
			r.File = name
		}
	}
	if r.Body != nil && r.File != "" {
		n.doc.fail(n, "the answer is %s or %s, and the tests cannot tell which", mediaType, r.File)
	}
	return r
}

// header returns one of several headers. Its name is the one of the member.
func (n node) header(name string) *Parameter {
	header := n.member(name).follow().parameter()
	header.Name = name
	return header
}
