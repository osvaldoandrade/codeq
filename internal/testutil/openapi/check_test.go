package openapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// expect fails the test unless err says what is wrong, or is nil when nothing is.
func expect(t *testing.T, what string, err error, wrong string) {
	t.Helper()
	switch {
	case wrong == "" && err != nil:
		t.Errorf("%s: %v; want no error", what, err)
	case wrong != "" && (err == nil || !strings.Contains(err.Error(), wrong)):
		t.Errorf("%s: %v; want an error that says %q", what, err, wrong)
	}
}

func TestCheckResponse(t *testing.T) {
	d := parse(t, petStore)
	get, put, deprecated := d.Find("GET", "/pets/7"), d.Find("PUT", "/pets/7"), d.Find("GET", "/cats/7")
	photo, png := d.Find("GET", "/pets/7/photo"), http.Header{"Content-Type": {"image/png"}}
	answered := func(more ...string) http.Header {
		h := http.Header{"Content-Type": {"application/json; charset=utf-8"}, "Version": {"3"}}
		for i := 0; i < len(more); i += 2 {
			h.Set(more[i], more[i+1])
		}
		return h
	}
	const pet = `{"name":"Rex","legs":4}`
	for what, tc := range map[string]struct {
		operation *Operation
		status    int
		header    http.Header
		body      string
		wrong     string
	}{
		"what is described":             {operation: get, status: 200, header: answered("Color", "brown", "Content-Length", "23"), body: pet},
		"no body, as described":         {operation: put, status: 204},
		"another status":                {operation: get, status: 404, body: `{"error":"no_pet"}`, wrong: "getPet has no answer with the status 404"},
		"a body where there is none":    {operation: put, status: 204, body: pet, wrong: "the answer 204 of putPet has 23 bytes after the headers, and the document has no body for it"},
		"a content type without a body": {operation: put, status: 204, header: http.Header{"Content-Type": {"application/json"}}, wrong: "the document does not mention the header Content-Type"},
		"no body where there is one":    {operation: get, status: 200, header: answered(), wrong: "the body is no JSON value"},
		"two values":                    {operation: get, status: 200, header: answered(), body: pet + pet, wrong: "the body is no JSON value"},
		"a file":                        {operation: photo, status: 200, header: png, body: "\x89PNG"},
		"an empty file":                 {operation: photo, status: 200, header: png, wrong: "the answer 200 of getPhoto has no body, and the document has image/png"},
		"another kind of file":          {operation: photo, status: 200, header: http.Header{"Content-Type": {"image/gif"}}, body: "GIF89a", wrong: `the content type is "image/gif" instead of image/png`},
		"another content type":          {operation: get, status: 200, header: answered("Content-Type", "text/plain"), body: pet, wrong: `the content type is "text/plain" instead of application/json`},
		"a header that is missing":      {operation: get, status: 200, header: http.Header{"Content-Type": {"application/json"}}, body: pet, wrong: "the header Version is missing"},
		"a header with a wrong type":    {operation: get, status: 200, header: answered("Version", "three"), body: pet, wrong: "Version: jsonschema validation failed"},
		"a header with a wrong value":   {operation: get, status: 200, header: answered("Color", "green"), body: pet, wrong: "Color: jsonschema validation failed"},
		"another header":                {operation: get, status: 200, header: answered("Location", "/pets/8"), body: pet, wrong: "the document does not mention the header Location"},
		"a field that is missing":       {operation: get, status: 200, header: answered(), body: `{"legs":4}`, wrong: "missing property 'name'"},
		"a field with a wrong value":    {operation: get, status: 200, header: answered(), body: `{"name":"Rex","legs":-1}`, wrong: "at '/legs'"},
		"a time that is none":           {operation: get, status: 200, header: answered(), body: `{"name":"Rex","legs":4,"born":"yesterday"}`, wrong: "is not valid date-time"},
		"a field without a mention":     {operation: get, status: 200, header: answered(), body: `{"name":"Rex","legs":4,"tail":true}`, wrong: "the document does not mention /tail"},
		"a deprecated operation":        {operation: deprecated, status: 204, header: http.Header{"Deprecation": {"@1798156800"}, "Link": {"</pets>"}}},
		"its refusal without the date":  {operation: deprecated, status: 404, header: http.Header{"Content-Type": {"application/json"}, "Link": {"</pets>"}}, body: `{"error":"no_pet"}`, wrong: "the header Deprecation is missing"},
		"the date on another operation": {operation: get, status: 200, header: answered("Deprecation", "@1798156800"), body: pet, wrong: "the document does not mention the header Deprecation"},
		"another error code":            {operation: put, status: 404, header: http.Header{"Content-Type": {"application/json"}}, body: `{"error":"no_dog"}`, wrong: "value must be 'no_pet'"},
	} {
		expect(t, what, tc.operation.CheckResponse(tc.status, tc.header, []byte(tc.body)), tc.wrong)
	}
}

func TestCheckRequest(t *testing.T) {
	d := parse(t, petStore)
	get, put := d.Find("GET", "/pets/7"), d.Find("PUT", "/pets/7")
	const pet = `{"name":"Rex","legs":4}`
	for what, tc := range map[string]struct {
		operation   *Operation
		query, body string
		wrong       string
	}{
		"what is described":                {operation: put, query: "dryRun=true&label.a=x", body: pet},
		"no body, as described":            {operation: get},
		"a body where there is none":       {operation: get, body: pet, wrong: "getPet takes no body"},
		"no body where there is one":       {operation: put, query: "dryRun=true", wrong: "the body is no JSON value"},
		"a field without a mention":        {operation: put, query: "dryRun=true", body: `{"name":"Rex","legs":4,"tail":true}`, wrong: "the document does not mention /tail"},
		"a parameter that is missing":      {operation: put, body: pet, wrong: "the parameter dryRun is missing"},
		"a parameter with a wrong type":    {operation: put, query: "dryRun=perhaps", body: pet, wrong: "dryRun: jsonschema validation failed"},
		"a parameter without a mention":    {operation: get, query: "color=brown", wrong: "the document does not mention query/color"},
		"a member that the object refuses": {operation: put, query: "dryRun=true&color=brown", body: pet, wrong: "additional properties 'color' not allowed"},
		"a member with a wrong value":      {operation: put, query: "dryRun=true&label.a=too-long", body: pet, wrong: "maxLength"},
	} {
		query, err := url.ParseQuery(tc.query)
		if err != nil {
			t.Fatal(err)
		}
		expect(t, what, tc.operation.CheckRequest(query, []byte(tc.body)), tc.wrong)
	}
}

func TestCheckDelivery(t *testing.T) {
	moved := parse(t, petStore).Webhooks["petMoved"]
	sent := func(more ...string) http.Header {
		h := http.Header{"Content-Type": {"application/json"}, "User-Agent": {"Go-http-client/1.1"}, "Accept-Encoding": {"gzip"}, "Content-Length": {"23"}, "X-Pet": {"7"}}
		for i := 0; i < len(more); i += 2 {
			h.Set(more[i], more[i+1])
		}
		return h
	}
	const pet = `{"name":"Rex","legs":4}`
	for what, tc := range map[string]struct {
		header http.Header
		body   string
		wrong  string
	}{
		"what is described":           {header: sent("X-Reason", "sale"), body: pet},
		"credentials":                 {header: sent("Authorization", "Basic QW5uOnB3"), body: pet},
		"a header that is missing":    {header: http.Header{"Content-Type": {"application/json"}}, body: pet, wrong: "the header X-Pet is missing"},
		"a header with a wrong value": {header: sent("X-Reason", "no more room"), body: pet, wrong: "X-Reason: jsonschema validation failed"},
		"another header":              {header: sent("X-Owner", "Ann"), body: pet, wrong: "the document does not mention the header X-Owner"},
		"another content type":        {header: sent("Content-Type", "text/plain"), body: pet, wrong: `the content type is "text/plain" instead of application/json`},
		"no body":                     {header: sent(), wrong: "the body is no JSON value"},
		"a field that is missing":     {header: sent(), body: `{"legs":4}`, wrong: "missing property 'name'"},
		"a field without a mention":   {header: sent(), body: `{"name":"Rex","legs":4,"tail":true}`, wrong: "the document does not mention /tail"},
	} {
		expect(t, what, moved.CheckDelivery(tc.header, []byte(tc.body)), tc.wrong)
	}
	moved.Security = []map[string][]string{{}}
	expect(t, "credentials that the document has not", moved.CheckDelivery(sent("Authorization", "Basic QW5uOnB3"), []byte(pet)),
		"the document does not mention the header Authorization")
}

func TestUnmentionedFields(t *testing.T) {
	d := parse(t, petStore)
	pets := d.Find("GET", "/pets/search").Responses[200].Body.Schema
	for body, wrong := range map[string]string{
		`{"pets":[{"name":"Rex","legs":4}],"byName":{"Rex":{"name":"Rex","legs":4}}}`:    "",
		`{"pets":[{"name":"Rex","legs":4,"notes":{"any":{"thing":1}},"warned":true}]}`:   "",
		`{"pets":[{"name":"Rex","legs":4,"owner":{"person":"Ann"}}]}`:                    "",
		`{"pets":[{"name":"Rex","legs":4,"owner":{"person":"Ann","age":7}}]}`:            "does not mention /pets/0/owner/age",
		`{"pets":[{"name":"Rex","legs":4},{"name":"Tom","legs":4,"tail":1,"fur":true}]}`: "does not mention /pets/1/fur, /pets/1/tail",
		`{"byName":{"Rex":{"name":"Rex","legs":4,"tail":1}}}`:                            "does not mention /byName/Rex/tail",
		`{"pets":[{"name":"Rex","legs":4,"toys":[{"name":"ball","round":true}]}]}`:       "does not mention /pets/0/toys/0/round",
	} {
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		expect(t, body, CheckValue(pets, value), wrong)
	}
}

func TestFieldsAndValues(t *testing.T) {
	d := parse(t, petStore)
	pet := map[string]bool{"legs": true, "born": false, "name": true, "notes": false, "toys": false, "owner": false, "warned": false}
	puppy := maps.Clone(pet)
	puppy["born"] = true // it requires more than the pet that it refers to
	for name, want := range map[string]map[string]bool{"Pet": pet, "Puppy": puppy} {
		if got := Fields(d.Schemas[name]); !maps.Equal(got, want) {
			t.Errorf("the fields of %s = %v, want %v", name, got, want)
		}
	}
	noPet := d.Find("PUT", "/pets/7").Responses[404].Body.Schema
	if got := Values(noPet, "error"); !slices.Equal(got, []string{"no_pet"}) {
		t.Errorf("values = %q, want the one that every enum has", got)
	}
	if got := Values(noPet, "message"); len(got) != 0 {
		t.Errorf("a field without an enum has the values %q", got)
	}
}

// failures is a test that only notes how it fails.
type failures struct {
	testing.TB
	errors []string
}

func (f *failures) Helper() {}

func (f *failures) Errorf(format string, args ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}

func TestCheckTypes(t *testing.T) {
	type animal struct {
		Legs   int       `json:"legs"`
		Born   time.Time `json:"born,omitzero"`
		Secret string    `json:"-"`
	}
	type request struct {
		Legs int    `json:"legs" binding:"required,min=1"`
		Born string `json:"born"`
	}
	for what, tc := range map[string]struct {
		schema string
		value  any
		wrong  string
	}{
		"the same fields":                {schema: "Animal", value: animal{}},
		"the type of a field":            {schema: "Litter.mother", value: animal{}},
		"the type of the entries":        {schema: "Litter.others", value: animal{}},
		"an embedded type":               {schema: "Animal", value: struct{ animal }{}},
		"a request that names its needs": {schema: "Animal", value: request{}},
		"a field without a description": {schema: "Animal", value: struct {
			animal
			Tail bool `json:"tail,omitempty"`
		}{}, wrong: "born:false legs:true tail:false"},
		"a field that the type lacks": {schema: "Animal", value: struct {
			Legs int `json:"legs"`
		}{}, wrong: "has\n  map[legs:true]"},
		"a field that may be missing":  {schema: "Animal", value: struct{ *animal }{}, wrong: "born:false legs:false"},
		"a schema that does not exist": {schema: "Cat", value: animal{}, wrong: "the document has no schema Cat for openapi.animal"},
		"a field that does not exist":  {schema: "Litter.father", value: animal{}, wrong: "the document has no schema Litter.father"},
	} {
		tb := &failures{TB: t}
		parse(t, petStore).CheckTypes(tb, map[string]any{tc.schema: tc.value})
		var err error
		if len(tb.errors) > 0 {
			err = errors.New(tb.errors[0])
		}
		expect(t, what, err, tc.wrong)
	}
}

func TestCheckLooksAtEveryExchange(t *testing.T) {
	// Each answer is written in two parts.
	answer := func(status int, header, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			for pair := range strings.SplitSeq(header, "; ") {
				name, value, _ := strings.Cut(pair, ": ")
				w.Header().Set(name, value)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body[:len(body)/2])
			_, _ = io.WriteString(w, body[len(body)/2:])
		}
	}
	const pet = `{"name":"Rex","legs":4}`
	asJSON := "Content-Type: application/json; Version: 1"
	for what, tc := range map[string]struct {
		request, body string
		next          http.HandlerFunc
		wrong         string
	}{
		"an answer that fits":                        {request: "GET /pets/7", next: answer(200, asJSON, pet)},
		"an answer that does not":                    {request: "GET /pets/7", next: answer(200, asJSON, `{"name":"Rex"}`), wrong: "missing property 'legs'"},
		"a status that is not described":             {request: "GET /pets/7", next: answer(500, asJSON, `{}`), wrong: "has no answer with the status 500"},
		"an accepted field without a mention":        {request: "PUT /pets/7?dryRun=true", body: `{"tail":1}`, next: answer(200, asJSON, pet), wrong: "does not mention body/tail"},
		"a refused field without a mention":          {request: "PUT /pets/7?dryRun=true", body: `{"tail":1}`, next: answer(404, "Content-Type: application/json", `{"error":"no_pet"}`)},
		"an accepted value outside the range":        {request: "PUT /pets/7?dryRun=true", body: `{"name":"Rex","legs":-1}`, next: answer(200, asJSON, pet), wrong: "at '/legs'"},
		"a refused value outside the range":          {request: "PUT /pets/7?dryRun=true", body: `{"name":"Rex","legs":-1}`, next: answer(404, "Content-Type: application/json", `{"error":"no_pet"}`)},
		"an accepted body without a field":           {request: "PUT /pets/7?dryRun=true", body: `{"name":"Rex"}`, next: answer(200, asJSON, pet), wrong: "missing property 'legs'"},
		"a null for a field that may be missing":     {request: "PUT /pets/7?dryRun=true", body: `{"name":"Rex","legs":4,"born":null,"toys":[{"name":null}]}`, next: answer(200, asJSON, pet)},
		"a null for a field that may not":            {request: "PUT /pets/7?dryRun=true", body: `{"name":null,"legs":4}`, next: answer(200, asJSON, pet), wrong: "missing property 'name'"},
		"a null for the whole body":                  {request: "PUT /pets/7?dryRun=true", body: `null`, next: answer(200, asJSON, pet), wrong: "missing property 'legs'"},
		"no body where the document wants one":       {request: "PUT /pets/7?dryRun=true", next: answer(200, asJSON, pet), wrong: "the document wants a JSON value as the body of putPet"},
		"an accepted parameter with a wrong value":   {request: "PUT /pets/7?dryRun=perhaps", body: pet, next: answer(200, asJSON, pet), wrong: "dryRun: jsonschema validation failed"},
		"an accepted parameter without a mention":    {request: "GET /pets/7?color=brown", next: answer(200, asJSON, pet), wrong: "does not mention query/color"},
		"a path that does not exist":                 {request: "GET /cats", next: answer(404, "Content-Type: application/json", `{"error":"not_found"}`)},
		"a path that the document does not know":     {request: "GET /cats", next: answer(200, asJSON, `[]`), wrong: "the document has no such operation, and the answer is 200 instead of 404"},
		"a path that does not exist, without a code": {request: "GET /cats", next: answer(404, "Content-Type: text/plain", `no such cat`), wrong: "the body is no JSON value"},
		"a path with a slash behind it":              {request: "GET /pets/7/", next: answer(301, "Location: /pets/7", "")},
		"the same without a redirect":                {request: "GET /pets/7/", next: answer(200, asJSON, pet), wrong: `the answer is 200 with the Location "" instead of a redirect to /pets/7`},
		"a redirect to another path":                 {request: "GET /pets/7/", next: answer(301, "Location: /pets", ""), wrong: `the answer is 301 with the Location "/pets" instead of a redirect to /pets/7`},
		"a file":                                     {request: "GET /pets/7/photo", next: answer(200, "Content-Type: image/png", strings.Repeat("\x89PNG", 1000))},
		"an empty file":                              {request: "GET /pets/7/photo", next: answer(200, "Content-Type: image/png", ""), wrong: "the answer 200 of getPhoto has no body, and the document has image/png"},
		"a route that is excluded":                   {request: "GET /metrics", next: answer(200, "Content-Type: text/plain", "pets 7")},
		"one with a parameter":                       {request: "POST /v1/codeq/admin/cluster/node/groups/3", next: answer(200, "Content-Type: text/plain", "pets 7")},
		"one with everything below a path":           {request: "GET /console/static/console.css", next: answer(200, "Content-Type: text/css", "p{}")},
		"its path with another method":               {request: "GET /v1/codeq/admin/cluster/node/groups/3", next: answer(200, asJSON, pet), wrong: "the document has no such operation"},
	} {
		tb := &failures{TB: t}
		checked := Check(tb, tc.next)
		checked.doc = parse(t, petStore)
		method, target, _ := strings.Cut(tc.request, " ")
		response := httptest.NewRecorder()
		checked.ServeHTTP(response, httptest.NewRequest(method, target, strings.NewReader(tc.body)))
		plain := httptest.NewRecorder()
		tc.next(plain, httptest.NewRequest(method, target, strings.NewReader(tc.body)))
		if response.Code != plain.Code || response.Body.String() != plain.Body.String() || response.Header().Get("Content-Type") != plain.Header().Get("Content-Type") {
			t.Errorf("%s: the client gets %d %q, want %d %q", what, response.Code, response.Body, plain.Code, plain.Body)
		}
		var err error
		if len(tb.errors) > 0 {
			err = errors.New(tb.errors[0])
		}
		expect(t, what, err, tc.wrong)
	}
}

// The client gets all of a file, and the recorder keeps its start. Of an answer in JSON it
// keeps everything, however long that is: the check reads it.
func TestTheRecorderKeepsTheStartOfAFile(t *testing.T) {
	part := []byte(strings.Repeat("7", fileKept*2/3))
	for of, want := range map[string]int{"image/png": fileKept, "": fileKept, "application/json; charset=utf-8": 3 * len(part)} {
		client := httptest.NewRecorder()
		answer := &recorder{ResponseWriter: client}
		answer.Header().Set("Content-Type", of)
		for range 3 {
			if n, err := answer.Write(part); n != len(part) || err != nil {
				t.Fatalf("%q: a write of %d bytes returns %d, %v", of, len(part), n, err)
			}
		}
		if got, sent := answer.body.Len(), client.Body.Len(); got != want || sent != 3*len(part) {
			t.Errorf("%q: the recorder has %d bytes and the client %d, want %d and %d", of, got, sent, want, 3*len(part))
		}
	}
}

func TestAllowNamesWhatATestDoesOnPurpose(t *testing.T) {
	tb := &failures{TB: t}
	checked := Check(tb, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	checked.doc = parse(t, petStore)
	put := func() {
		body := `{"name":"Rex","legs":-1,"toys":[{"round":true}]}`
		checked.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/pets/7?dryRun=true&color=brown", strings.NewReader(body)))
	}
	checked.Allow("color", "round", "legs")
	put()
	if len(tb.errors) > 0 {
		t.Errorf("what the test allows fails it: %q", tb.errors)
	}
	for _, tc := range []struct{ allowed, wrong string }{
		{"color round", "at '/legs'"},
		{"color legs", "does not mention body/toys/0/round"},
		{"round legs", "additional properties 'color' not allowed"},
	} {
		tb.errors, checked.allowed = nil, strings.Fields(tc.allowed)
		if put(); len(tb.errors) != 1 || !strings.Contains(tb.errors[0], tc.wrong) {
			t.Errorf("with %q allowed the errors are %q, want one that says %q", tc.allowed, tb.errors, tc.wrong)
		}
	}
}

func TestCheckRemembersTheAnswers(t *testing.T) {
	d := parse(t, petStore)
	checked := Check(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	checked.doc = d
	checked.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
	health := d.Find("GET", "/health")
	if !checked.Saw(health, 204) || checked.Saw(health, 200) || checked.Saw(d.Find("GET", "/pets/7"), 204) {
		t.Error("Saw does not tell the answers that were given from the others")
	}
}

// deaf is the connection of a client that has gone.
type deaf struct{ *httptest.ResponseRecorder }

func (deaf) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestCheckLeavesOutWhatNobodyGets(t *testing.T) {
	tb := &failures{TB: t}
	checked := Check(tb, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "half an ans") }))
	checked.doc = parse(t, petStore)
	gone, leave := context.WithCancel(t.Context())
	leave()
	checked.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", http.NoBody).WithContext(gone))
	checked.ServeHTTP(deaf{httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
	if len(tb.errors) > 0 {
		t.Errorf("an answer that nobody gets fails the test: %q", tb.errors)
	}
	checked.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", http.NoBody))
	if len(tb.errors) != 1 {
		t.Errorf("the same answer to a client that waits gives the errors %q, want one", tb.errors)
	}
}
