package openapi

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// The schema that the OpenAPI Initiative publishes for documents of version 3.1,
// from https://spec.openapis.org/oas/3.1/schema/2026-11-05. Its license is the
// Apache License 2.0, in the file next to it.
const officialSchema = "testdata/oas-3.1-2026-11-05.json"

// strictSchema is the official schema with a rule for what it leaves open: the
// schemas inside a document are JSON Schema 2020-12 and have no unknown keyword.
// Without it a misspelled keyword would be one that asks for nothing.
const strictSchema = `{
	"$id": "https://codeq.invalid/strict-openapi",
	"$schema": "https://json-schema.org/draft/2020-12/schema",
	"$ref": "https://spec.openapis.org/oas/3.1/schema/2026-11-05",
	"$defs": {"schema": {
		"$dynamicAnchor": "meta",
		"$ref": "https://json-schema.org/draft/2020-12/schema",
		"unevaluatedProperties": false
	}}
}`

func strictOpenAPI(t *testing.T) *jsonschema.Schema {
	t.Helper()
	official, err := os.Open(officialSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = official.Close() }()
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	for id, source := range map[string]interface{ Read([]byte) (int, error) }{
		"https://spec.openapis.org/oas/3.1/schema/2026-11-05": official,
		"https://codeq.invalid/strict-openapi":                strings.NewReader(strictSchema),
	} {
		schema, err := jsonschema.UnmarshalJSON(source)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if err := compiler.AddResource(id, schema); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := compiler.Compile("https://codeq.invalid/strict-openapi")
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestTheDocumentIsValid(t *testing.T) {
	schema := strictOpenAPI(t)
	if err := invalid(schema.Validate(API(t).root)); err != nil {
		t.Errorf("api/openapi/codeq.v1.yaml is not OpenAPI 3.1: %v", err)
	}
	for what, broken := range map[string]string{
		"a misspelled keyword of a schema":          strings.Replace(petStore, "minimum: 0", "minimun: 0", 1),
		"a misspelled keyword deep inside a schema": strings.Replace(petStore, "format: date-time", "formt: date-time", 1),
		"a misspelled member of an operation":       strings.Replace(petStore, "summary:", "summaryy:", 1),
	} {
		d, err := Parse([]byte(broken))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if schema.Validate(d.root) == nil {
			t.Errorf("%s passes for valid", what)
		}
	}
	if err := invalid(schema.Validate(parse(t, petStore).root)); err != nil {
		t.Errorf("the document of these tests is not OpenAPI 3.1: %v", err)
	}
}

// all returns the operations of the server and the requests that it sends.
func (d *Document) all() []*Operation {
	return slices.AppendSeq(slices.Clone(d.Operations), maps.Values(d.Webhooks))
}

// Every example in the document fits its schema, and has no field that the
// schema does not mention.
func TestTheExamplesFit(t *testing.T) {
	d := API(t)
	examples := 0
	check := func(where string, schema *jsonschema.Schema, value any) {
		t.Helper()
		examples++
		if err := CheckValue(schema, value); err != nil {
			t.Errorf("%s: %v", where, err)
		}
	}
	body := func(where string, b *Body) {
		t.Helper()
		if b == nil {
			return
		}
		for name, value := range b.Examples {
			check(where+", "+name, b.Schema, value)
		}
	}
	for _, o := range d.all() {
		body("the request of "+o.ID, o.Request)
		for _, p := range o.Parameters {
			if p.Example != nil {
				check("the parameter "+p.Name+" of "+o.ID, p.Schema, p.Example)
			}
		}
		for status, response := range o.Responses {
			body(answerOf(o, status), response.Body)
			for _, h := range response.Headers {
				if h.Example != nil {
					check("the header "+h.Name, h.Schema, h.Example)
				}
			}
		}
	}
	for name, schema := range d.Schemas {
		for _, value := range schema.Examples {
			check("the schema "+name, schema, value)
		}
	}
	if examples < 100 {
		t.Errorf("the document has %d examples; the test does not find them any more", examples)
	}
}

// Every operation has a name of its own, one of the tags, and a text for people.
func TestEveryOperationIsExplained(t *testing.T) {
	d := API(t)
	if want := []string{"tasks", "results", "workers", "queues", "topics", "messages", "schedules", "callbacks", "audit", "tokens", "cluster", "health"}; !slices.Equal(d.Tags, want) {
		t.Errorf("tags = %q, want %q", d.Tags, want)
	}
	routes, used := map[string]string{}, map[string]bool{}
	for _, o := range d.all() {
		route := o.Method + " " + o.Path
		if other, taken := routes[o.ID]; taken || o.ID == "" {
			t.Errorf("%s has the operationId %q, which %q has too", route, o.ID, other)
		}
		routes[o.ID] = route
		if len(o.Tags) != 1 || !slices.Contains(d.Tags, o.Tags[0]) {
			t.Errorf("%s has the tags %q, want one of %q", route, o.Tags, d.Tags)
		}
		for _, tag := range o.Tags {
			used[tag] = true
		}
		if o.Summary == "" || strings.HasSuffix(o.Summary, ".") || o.Description == "" {
			t.Errorf("%s needs a summary without a full stop and a description", route)
		}
		if o.Security == nil {
			t.Errorf("%s does not say which token it needs; an operation without one has an empty list", route)
		}
	}
	if len(used) != len(d.Tags) {
		t.Errorf("the operations use the tags %q of %q", slices.Sorted(maps.Keys(used)), d.Tags)
	}
}

// Something refers to every component. One that nothing uses describes what the
// API does not have.
func TestEveryComponentIsUsed(t *testing.T) {
	d := API(t)
	text, err := json.Marshal(d.root)
	if err != nil {
		t.Fatal(err)
	}
	components, found := d.at("components"), 0
	for _, kind := range components.names() {
		if kind == "securitySchemes" {
			continue // an operation names those without a reference
		}
		for _, name := range components.member(kind).names() {
			found++
			if ref := "#/components/" + kind + "/" + name; !strings.Contains(string(text), `"`+ref+`"`) {
				t.Errorf("nothing refers to %s", ref)
			}
		}
	}
	if found < 80 {
		t.Errorf("the document has %d components; the test does not find them any more", found)
	}
}

// patternsOf returns every pattern in a part of a document, for a value and for the names
// of fields.
func patternsOf(part any) []string {
	var patterns []string
	switch part := part.(type) {
	case map[string]any:
		for key, value := range part {
			switch pattern, isText := value.(string); {
			case key == "pattern" && isText:
				patterns = append(patterns, pattern)
			case key == "patternProperties":
				patterns = slices.AppendSeq(patterns, maps.Keys(value.(map[string]any)))
			}
			patterns = append(patterns, patternsOf(value)...)
		}
	case []any:
		for _, value := range part {
			patterns = append(patterns, patternsOf(value)...)
		}
	}
	return patterns
}

// The length of a name stands in maxLength. When a release allows longer names, a number
// rises there. Of two patterns nobody can tell which one allows more.
func TestNoPatternHoldsALength(t *testing.T) {
	length := regexp.MustCompile(`\{[0-9]+,[0-9]+\}`)
	withLength := func(d *Document) []string {
		return slices.DeleteFunc(patternsOf(d.root), func(pattern string) bool { return !length.MatchString(pattern) })
	}
	if found := withLength(API(t)); len(found) > 0 {
		t.Errorf("these patterns hold a length, which belongs in maxLength: %q", found)
	}
	for _, holding := range []string{"pattern: '^[a-z]{1,9}$'", "patternProperties: {'^[a-z]{1,9}$': {}}"} {
		pets := strings.Replace(petStore, "legs: {type: integer, minimum: 0}", "legs: {"+holding+"}", 1)
		if found := withLength(parse(t, pets)); len(found) != 1 {
			t.Errorf("the length in %s is not found", holding)
		}
	}
}

// A client accepts a field that a later release adds, so no schema of an answer, or
// of what a webhook gets, forbids the fields that it does not mention.
func TestAnswersMayGetMoreFields(t *testing.T) {
	forbidding := func(d *Document) []string {
		sent := map[string]*Body{}
		for name, webhook := range d.Webhooks {
			sent[name] = webhook.Request
		}
		for _, o := range d.Operations {
			for status, response := range o.Responses {
				sent[answerOf(o, status)] = response.Body
			}
		}
		var found []string
		for what, body := range sent {
			if body != nil && slices.ContainsFunc(everySchema(body.Schema), func(schema *jsonschema.Schema) bool {
				return schema.AdditionalProperties == false || schema.UnevaluatedProperties != nil
			}) {
				found = append(found, what)
			}
		}
		slices.Sort(found)
		return found
	}
	if found := forbidding(API(t)); len(found) > 0 {
		t.Errorf("these forbid fields that they do not mention: %q", found)
	}
	for _, strict := range []string{"additionalProperties: false", "unevaluatedProperties: false"} {
		pets := strings.Replace(petStore, "format: date-time}", "format: date-time}\n      "+strict, 1)
		if found, want := forbidding(parse(t, pets)), []string{"getPet 200", "petMoved", "putPet 200", "searchPets 200"}; !slices.Equal(found, want) {
			t.Errorf("a schema that says %q is found in %q, want %q", strict, found, want)
		}
	}
}

// The description of a field says what the server does without it. The generators
// of clients take a field with a `default` for one that is always there: a
// request would have to send it, and an answer that leaves it out would be wrong.
func TestNoFieldHasADefault(t *testing.T) {
	withDefault := func(d *Document) []string {
		var bodies []*jsonschema.Schema
		for _, o := range d.all() {
			if o.Request != nil {
				bodies = append(bodies, o.Request.Schema)
			}
			for _, response := range o.Responses {
				if response.Body != nil {
					bodies = append(bodies, response.Body.Schema)
				}
			}
		}
		found := map[string]bool{}
		for _, body := range bodies {
			for _, schema := range everySchema(body) {
				if schema.Default != nil {
					found[schema.Location] = true
				}
			}
		}
		return slices.Sorted(maps.Keys(found))
	}
	if found := withDefault(API(t)); len(found) > 0 {
		t.Errorf("these fields have a default, which belongs in their description: %q", found)
	}
	pets := strings.Replace(petStore, "legs: {type: integer, minimum: 0}", "legs: {type: integer, minimum: 0, default: 4}", 1)
	if found := withDefault(parse(t, pets)); len(found) != 1 || !strings.HasSuffix(found[0], "/Animal/properties/legs") {
		t.Errorf("the fields with a default are %q, want the legs of an animal", found)
	}
}

// everySchema returns a schema and all that it refers to or consists of.
func everySchema(schema *jsonschema.Schema) []*jsonschema.Schema {
	var all []*jsonschema.Schema
	for rest := []*jsonschema.Schema{schema}; len(rest) > 0; {
		parts := partsOf(rest)
		rest = nil
		for _, part := range parts {
			if slices.Contains(all, part) {
				continue
			}
			all = append(all, part)
			rest = slices.AppendSeq(append(rest, part.Items2020), maps.Values(part.Properties))
			if others, ok := part.AdditionalProperties.(*jsonschema.Schema); ok {
				rest = append(rest, others)
			}
		}
	}
	return all
}

// The binaries have neither the validator nor this package in them.
func TestTheValidatorIsForTestsOnly(t *testing.T) {
	uses := func(packages ...string) []string {
		list := exec.CommandContext(t.Context(), "go", append([]string{"list", "-deps"}, packages...)...)
		list.Dir = shipped.Path()
		out, err := list.Output()
		if err != nil {
			t.Fatalf("go list: %v", err)
		}
		return slices.DeleteFunc(strings.Fields(string(out)), func(name string) bool {
			return !strings.Contains(name, "jsonschema") && !strings.Contains(name, "codeq/internal/testutil")
		})
	}
	if found := uses("./cmd/server", "./cmd/codeq"); len(found) > 0 {
		t.Errorf("the binaries depend on %q, which is there for the tests", found)
	}
	if found := uses("./internal/testutil/openapi"); len(found) < 2 {
		t.Errorf("this test finds only %q in the package that uses the validator", found)
	}
}

func parse(t *testing.T, document string) *Document {
	t.Helper()
	d, err := Parse([]byte(document))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParse(t *testing.T) {
	d := parse(t, petStore)
	if !slices.Equal(d.Tags, []string{"pets", "health"}) {
		t.Errorf("tags = %q", d.Tags)
	}
	if got := slices.Sorted(maps.Keys(d.Schemas)); !slices.Equal(got, []string{"Animal", "Error", "Litter", "Pet", "Puppy"}) {
		t.Errorf("schemas = %q", got)
	}
	put := d.Find("PUT", "/pets/7")
	if put == nil {
		t.Fatal("the document has no PUT /pets/{id}")
	}
	if put.ID != "putPet" || put.Summary != "Store a pet" || put.Description != "Stores it." || put.Path != "/pets/{id}" ||
		!slices.Equal(put.Tags, []string{"pets"}) || len(put.Security) != 1 || !slices.Equal(put.Security[0]["token"], []string{"pets:write"}) {
		t.Errorf("operation = %+v", put)
	}
	if put.Request == nil || !put.Request.Required || len(put.Request.Examples) != 1 || put.Request.Schema == nil {
		t.Errorf("request = %+v", put.Request)
	}
	if got := slices.Sorted(maps.Keys(put.Responses)); !slices.Equal(got, []int{200, 204, 404}) {
		t.Errorf("statuses = %v", got)
	}
	if put.Responses[404].Description != "There is no such pet." || put.Responses[204].Body != nil {
		t.Errorf("responses = %+v", put.Responses)
	}
	if photo := d.Find("GET", "/pets/7/photo").Responses[200]; photo.File != "image/png" || photo.Body != nil {
		t.Errorf("the answer that is a file = %+v", photo)
	}
	var names []string
	for _, p := range put.Parameters {
		names = append(names, p.In+" "+p.Name)
	}
	if !slices.Equal(names, []string{"path id", "query dryRun", "query labels"}) {
		t.Errorf("parameters = %q", names)
	}
	moved := d.Webhooks["petMoved"]
	if len(d.Webhooks) != 1 || moved == nil {
		t.Fatalf("webhooks = %v", d.Webhooks)
	}
	if moved.ID != "petMoved" || moved.Method != http.MethodPost || len(moved.Parameters) != 2 || moved.Request == nil || len(moved.Request.Examples) != 1 {
		t.Errorf("webhook = %+v", moved)
	}
	if slices.ContainsFunc(d.Operations, func(o *Operation) bool { return o.ID == moved.ID }) {
		t.Error("the webhook passes for an operation of the server")
	}
}

func TestParseRefusesWhatItCannotUse(t *testing.T) {
	for what, document := range map[string]string{
		"no YAML":                       "a: b: c",
		"a key that is no text":         "200: x",
		"a reference to nothing":        strings.Replace(petStore, "#/components/responses/NoPet", "#/components/responses/Nobody", 1),
		"a schema that refers nowhere":  strings.Replace(petStore, "#/components/schemas/Animal", "#/components/schemas/Unicorn", 1),
		"a schema that is none":         strings.Replace(petStore, "type: integer", "type: number of legs", 1),
		"a range of statuses":           strings.Replace(petStore, "'404':", "4XX:", 1),
		"a parameter with a wrong type": strings.Replace(petStore, "required: true", "required: always", 1),
		"an answer of two kinds":        strings.Replace(petStore, "image/png: {}", "image/png: {}, application/json: {schema: {type: string}}", 1),
		"a deprecation without header":  strings.Replace(petStore, "    Deprecation: {", "    Sunset: {", 1),
	} {
		if _, err := Parse([]byte(document)); err == nil {
			t.Errorf("%s: Parse returns no error", what)
		}
	}
}

func TestFindDecidesAsTheRouter(t *testing.T) {
	d := parse(t, petStore)
	for request, want := range map[string]string{
		"GET /pets/7":       "getPet",
		"GET /pets/search":  "searchPets",
		"PUT /pets/search":  "putPet", // the path without a parameter has no PUT
		"GET /pets":         "",
		"GET /pets/":        "",
		"GET /pets/7/toys":  "",
		"POST /pets/7":      "",
		"get /pets/7":       "",
		"GET /pets/%2Fetc":  "getPet",
		"GET /health":       "getHealth",
		"DELETE /health/no": "",
	} {
		method, path, _ := strings.Cut(request, " ")
		got := ""
		if o := d.Find(method, path); o != nil {
			got = o.ID
		}
		if got != want {
			t.Errorf("%s belongs to %q, want %q", request, got, want)
		}
	}
}

const petStore = `
openapi: 3.1.0
info: {title: pets, version: v1}
tags:
  - name: pets
  - name: health
paths:
  /pets/{id}:
    parameters:
      - {name: id, in: path, required: true, schema: {type: string}}
    get:
      operationId: getPet
      responses:
        '200': {$ref: '#/components/responses/Pet'}
    put:
      operationId: putPet
      tags: [pets]
      summary: Store a pet
      description: Stores it.
      security: [{token: ['pets:write']}]
      parameters:
        - {name: dryRun, in: query, required: true, schema: {type: boolean}}
        - name: labels
          in: query
          explode: true
          schema:
            type: object
            patternProperties: {'^label\.': {type: string, maxLength: 5}}
            additionalProperties: false
      requestBody:
        required: true
        content:
          application/json:
            schema: {$ref: '#/components/schemas/Pet'}
            examples:
              dog: {value: {name: Rex, legs: 4}}
      responses:
        '200': {$ref: '#/components/responses/Pet'}
        '204': {description: Nothing changed.}
        '404': {$ref: '#/components/responses/NoPet'}
  /pets/search:
    get:
      operationId: searchPets
      responses:
        '200':
          description: The pets.
          content:
            application/json:
              schema:
                type: object
                properties:
                  pets: {type: array, items: {$ref: '#/components/schemas/Pet'}}
                  byName: {type: object, additionalProperties: {$ref: '#/components/schemas/Pet'}}
  /pets/{id}/photo:
    get:
      operationId: getPhoto
      responses:
        '200': {description: The photo., content: {image/png: {}}}
  /cats/{id}:
    get:
      operationId: getCat
      deprecated: true
      responses:
        '204': {description: Cats come and go.}
        '404': {$ref: '#/components/responses/NoPet'}
  /health:
    get:
      operationId: getHealth
      tags: [health]
      responses:
        '204': {description: Alive.}
webhooks:
  petMoved:
    parameters:
      - {name: X-Pet, in: header, required: true, schema: {type: string}}
    post:
      operationId: petMoved
      security: [{}, {token: []}]
      parameters:
        - {name: X-Reason, in: header, schema: {type: string, maxLength: 5}}
      requestBody:
        required: true
        content:
          application/json:
            schema: {$ref: '#/components/schemas/Pet'}
            example: {name: Rex, legs: 4}
      responses:
        2XX: {description: The new owner knows.}
components:
  securitySchemes:
    token: {type: http, scheme: bearer}
  headers:
    Deprecation: {required: true, schema: {type: string, pattern: '^@[0-9]+$'}}
    Link: {required: true, schema: {type: string}}
  responses:
    Pet:
      description: The pet.
      headers:
        Version: {required: true, schema: {type: integer}}
        Color: {schema: {type: string, enum: [brown]}}
      content:
        application/json:
          schema: {$ref: '#/components/schemas/Pet'}
          example: {name: Rex, legs: 4}
    NoPet:
      description: There is no such pet.
      content:
        application/json:
          schema:
            allOf:
              - $ref: '#/components/schemas/Error'
              - properties: {error: {enum: [no_pet]}}
  schemas:
    Error:
      type: object
      required: [error]
      properties: {error: {type: string, enum: [no_pet, no_owner, not_found]}}
    Animal:
      type: object
      required: [legs]
      properties:
        legs: {type: integer, minimum: 0}
        born: {type: string, format: date-time}
    Pet:
      allOf:
        - $ref: '#/components/schemas/Animal'
        - required: [name]
          properties:
            name: {type: string}
            notes: {description: Anything.}
            toys: {type: array, items: {type: object, properties: {name: {type: string}}}}
            owner:
              oneOf:
                - properties: {person: {type: string}}
                  required: [person]
                - properties: {shelter: {type: string}}
                  required: [shelter]
      if: {required: [notes]}
      then: {properties: {warned: {type: boolean}}}
    Puppy:
      $ref: '#/components/schemas/Pet'
      required: [born]
    Litter:
      type: object
      properties:
        mother: {$ref: '#/components/schemas/Animal'}
        others: {type: array, items: {$ref: '#/components/schemas/Animal'}}
`
