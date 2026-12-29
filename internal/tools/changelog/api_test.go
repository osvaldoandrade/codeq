package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// oasdiff is the program that compares two OpenAPI documents. "make api-check"
// installs it and gives its path; without it the tests that need it are skipped.
var oasdiff = flag.String("oasdiff", "", "path of the oasdiff program")

// apiReport is the name of the report in the repository of a test.
const apiReport = "report.json"

// changeOf returns the entry of a report that says that a parameter is gone.
func changeOf(operation, path string) string {
	return fmt.Sprintf(`{"id": "request-parameter-removed", "text": "deleted the parameter", "level": 2, "operation": %q, "path": %q}`, operation, path)
}

// checkAPI runs the command on the report of the repository at dir.
func checkAPI(t *testing.T, dir, since string) result {
	t.Helper()
	return changelog(t, dir, commandAPI, since, "--"+reportFlag, apiReport)
}

func TestAPISaysWhatToAnnounceAndWhere(t *testing.T) {
	t.Parallel()
	dir := newRepo(t, map[string]string{"added-1-owner.md": "- `GET /v1/codeq/jobs` says who owns a job.\n"})
	writeFile(t, dir, apiReport, `[
		{"id": "request-parameter-removed", "text": "deleted the parameter `+"`format`"+`", "level": 2, "operation": "GET", "path": "/v1/codeq/jobs"},
		{"id": "response-optional-property-removed", "text": "removed the field `+"`note`"+`", "level": 1, "operation": "GET", "path": "/v1/codeq/jobs"},
		{"id": "response-optional-property-added", "text": "added the field `+"`owner`"+`", "level": 1, "operation": "GET", "path": "/v1/codeq/jobs"},
		{"id": "api-path-removed-without-deprecation", "text": "removed the path", "level": 3, "operation": "DELETE", "path": "/v1/codeq/jobs/{id}"}
	]`)
	got := checkAPI(t, dir, "v0.5.16")
	const want = "changelog: this breaks clients of v0.5.16, and the changelog does not announce it:\n" +
		"changelog:   GET /v1/codeq/jobs: deleted the parameter `format`\n" +
		"changelog:   GET /v1/codeq/jobs: removed the field `note`\n" +
		"changelog:   DELETE /v1/codeq/jobs/{id}: removed the path\n" +
		"changelog: Take it back, or create changelog.d/breaking-<issue>-<slug>.md (removed-<issue>-<slug>.md when something is gone).\n" +
		"changelog: The file has to name `GET /v1/codeq/jobs`, `DELETE /v1/codeq/jobs/{id}`, and it says what a client has to do.\n"
	if got.status != exitFailed || got.stdout != "" || got.stderr != want {
		t.Errorf("status %d, stdout %q, stderr\n%s\nwant status %d and\n%s", got.status, got.stdout, got.stderr, exitFailed, want)
	}
}

// requireAnnounced fails when the command finds the only change of the report
// announced in another file than this one; an empty name is for a change that no file
// announces.
func requireAnnounced(t *testing.T, got result, file string) {
	t.Helper()
	switch {
	case file == "" && got.status != exitFailed:
		t.Errorf("status %d, stdout %q; want a change that nobody announces", got.status, got.stdout)
	case file != "" && (got.status != exitOK || !strings.HasSuffix(got.stdout, "deleted the parameter ("+file+")\n")):
		t.Errorf("status %d, stdout %q, stderr %q; want a change that %s announces", got.status, got.stdout, got.stderr, file)
	}
}

func TestAPIAcceptsWhatAFragmentAnnounces(t *testing.T) {
	t.Parallel()
	jobs := changeOf("GET", "/v1/codeq/jobs")
	event := changeOf("POST", "webhook:job.done")
	everything := changeOf("", "")
	cases := map[string]struct {
		change    string
		category  string
		text      string
		announced bool
	}{
		"breaking":                     {jobs, categoryBreaking, "`GET /v1/codeq/jobs` has no `format`.", true},
		"removed":                      {jobs, categoryRemoved, "The `format` of `GET /v1/codeq/jobs`.", true},
		"in two lines":                 {jobs, categoryBreaking, "There is no `format` in `GET\n  /v1/codeq/jobs`.", true},
		"with a query":                 {jobs, categoryBreaking, "`GET /v1/codeq/jobs?format=list` is an error.", true},
		"without marks":                {jobs, categoryBreaking, "GET /v1/codeq/jobs.", true},
		"another category":             {jobs, "changed", "`GET /v1/codeq/jobs` has no `format`.", false},
		"announced for later":          {jobs, categoryUpcoming, "`GET /v1/codeq/jobs` loses `format`.", false},
		"another method":               {jobs, categoryBreaking, "`POST /v1/codeq/jobs` has no `format`.", false},
		"a longer path":                {jobs, categoryBreaking, "`GET /v1/codeq/jobs/{id}` has no `format`.", false},
		"a longer name":                {jobs, categoryBreaking, "`GET /v1/codeq/jobs-done` has no `format`.", false},
		"no method":                    {jobs, categoryBreaking, "`/v1/codeq/jobs` has no `format`.", false},
		"an event":                     {event, categoryBreaking, "`job.done` has no `result`.", true},
		"a part of the name of one":    {event, categoryBreaking, "`old.job.done` has no `result`.", false},
		"the whole API":                {everything, categoryBreaking, "Every request to `/v1/codeq` needs a key.", true},
		"one operation of a whole API": {everything, categoryBreaking, "`GET /v1/codeq/jobs` needs a key.", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			file := tc.category + "-1-jobs.md"
			dir := newRepo(t, map[string]string{file: "- " + tc.text + "\n"})
			writeFile(t, dir, apiReport, "["+tc.change+"]")
			want := ""
			if tc.announced {
				want = fragmentsDir + "/" + file
			}
			requireAnnounced(t, checkAPI(t, dir, "0.5.16"), want)
		})
	}
}

// The commit of a release has no fragments any more: they are a section of the
// changelog.
func TestAPIAcceptsWhatTheNewerReleasesAnnounce(t *testing.T) {
	t.Parallel()
	const released = changelogIntro + `
## [0.7.0] - 2027-02-15

### Added

- GET /v1/codeq/added has a note.

### Removed

- GET /v1/codeq/removed has no format.

## [0.6.0] - 2027-01-15

### Breaking changes

- GET /v1/codeq/breaking has no format.

### Fixed

- GET /v1/codeq/fixed has the right format.
`
	cases := []struct {
		path      string
		since     string
		announced bool
	}{
		{"/v1/codeq/removed", "0.6.0", true},
		{"/v1/codeq/removed", "0.7.0", false}, // the clients of 0.7.0 have no such parameter
		{"/v1/codeq/breaking", "0.6.0", false},
		{"/v1/codeq/added", "0.6.0", false},
		{"/v1/codeq/fixed", "0.6.0", false},
		{"/v1/codeq/removed", "0.5.16", false}, // nothing says that 0.5.16 is older
	}
	for _, tc := range cases {
		dir := newRepo(t, nil)
		writeFile(t, dir, changelogFile, released)
		writeFile(t, dir, apiReport, "["+changeOf("GET", tc.path)+"]")
		want := ""
		if tc.announced {
			want = changelogFile
		}
		t.Run(tc.path+" since "+tc.since, func(t *testing.T) { requireAnnounced(t, checkAPI(t, dir, tc.since), want) })
	}
}

func TestAPIRefusesWhatIsNotAReport(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"nothing":            "",
		"a text":             "1 breaking change",
		"another shape":      `{"changes": []}`,
		"no names":           `[{"level": 3}]`,
		"no level":           `[{"id": "webhook-removed"}]`,
		"a level of its own": `[{"id": "webhook-removed", "level": 4}]`,
		"a level as a word":  `[{"id": "webhook-removed", "level": "error"}]`,
	} {
		dir := newRepo(t, nil)
		writeFile(t, dir, apiReport, content)
		got := checkAPI(t, dir, "0.5.16")
		if got.status != exitFailed || !strings.HasPrefix(got.stderr, "changelog: "+apiReport+" is not a report of ") {
			t.Errorf("%s: status %d, stderr %q", name, got.status, got.stderr)
		}
	}
	if got := checkAPI(t, newRepo(t, nil), "0.5.16"); got.status != exitFailed || !strings.Contains(got.stderr, apiReport) {
		t.Errorf("no report: status %d, stderr %q", got.status, got.stderr)
	}
}

// runOasdiff returns what the program prints. It needs the program that the flag
// gives.
func runOasdiff(t *testing.T, args ...string) string {
	t.Helper()
	if *oasdiff == "" {
		t.Skip("it needs oasdiff: run make api-check")
	}
	out, err := exec.CommandContext(t.Context(), *oasdiff, args...).Output()
	if err != nil {
		t.Fatalf("oasdiff %q: %v", args, err)
	}
	return string(out)
}

// smallAPI is the document of an API with one of each thing that a client depends on.
const smallAPI = `openapi: 3.1.0
info: {title: Jobs, version: v1}
security: [{producer: []}]
paths:
  /v1/codeq/jobs:
    get:
      parameters:
        - {name: limit, in: query, schema: {type: integer, maximum: 100, default: 50}}
        - {name: state, in: query, schema: {type: string, enum: [READY, DONE]}}
        - {name: page, in: query, deprecated: true, schema: {type: integer}}
      responses:
        "200": {description: The jobs., content: {application/json: {schema: {type: array, items: {$ref: "#/components/schemas/Job"}}}}}
    post:
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [command]
              properties:
                command: {type: string, maxLength: 200}
                priority: {type: [integer, "null"], maximum: 9, default: 0}
                urgent: {type: boolean, deprecated: true}
      responses:
        "202":
          description: The server has the job.
          headers: {Location: {schema: {type: string}}}
          content: {application/json: {schema: {$ref: "#/components/schemas/Job"}}}
        "409": {description: There is such a job., content: {application/json: {schema: {$ref: "#/components/schemas/Error"}}}}
    put: {deprecated: true, responses: {"204": {description: The jobs are new.}}}
  /v1/codeq/jobs/{id}:
    parameters: [{name: id, in: path, required: true, schema: {type: string}}]
    get: {responses: {"200": {description: The job., content: {application/json: {schema: {$ref: "#/components/schemas/Job"}}}}}}
    delete: {responses: {"204": {description: The job is gone.}}}
  /v1/codeq/health: {get: {responses: {"204": {description: The server works.}}}}
  /v1/codeq/old: {get: {deprecated: true, responses: {"204": {description: The server works.}}}}
webhooks:
  job.done:
    post:
      parameters:
        - {name: X-Try, in: header, schema: {type: integer}}
        - {name: X-Signature, in: header, required: true, schema: {type: string}}
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [id]
              properties:
                id: {type: string}
                result: {type: string, enum: [PASSED, FAILED]}
      responses: {"204": {description: The event has arrived.}}
  job.over: {post: {deprecated: true, responses: {"204": {description: The event has arrived.}}}}
components:
  securitySchemes:
    producer: {type: http, scheme: bearer}
  schemas:
    Job:
      type: object
      required: [id, number, state]
      properties:
        id: {type: string}
        number: {type: integer, deprecated: true}
        state: {type: string, enum: [READY, DONE]}
        note: {type: string}
    Error:
      type: object
      required: [error]
      properties:
        error: {type: string, enum: [conflict, unavailable]}
`

// edited returns the document with one part replaced. Without a replacement the line
// of the part goes.
func edited(t *testing.T, part, replacement string) string {
	t.Helper()
	if strings.Count(smallAPI, part) != 1 {
		t.Fatalf("the document has %d times %s", strings.Count(smallAPI, part), part)
	}
	if replacement != "" {
		return strings.Replace(smallAPI, part, replacement, 1)
	}
	lines := strings.SplitAfter(smallAPI, "\n")
	return strings.Join(slices.DeleteFunc(lines, func(line string) bool { return strings.Contains(line, part) }), "")
}

// checkEdited compares the document with an edited one, as "make api-check" does it,
// in a repository that announces nothing.
func checkEdited(t *testing.T, part, replacement string) result {
	t.Helper()
	dir := newRepo(t, nil)
	writeFile(t, dir, "old.yaml", smallAPI)
	writeFile(t, dir, "new.yaml", edited(t, part, replacement))
	writeFile(t, dir, apiReport, runOasdiff(t, "changelog", "--format", "json", filepath.Join(dir, "old.yaml"), filepath.Join(dir, "new.yaml")))
	return checkAPI(t, dir, "0.5.16")
}

func TestWhatBreaksClients(t *testing.T) {
	t.Parallel()
	const (
		list   = "GET /v1/codeq/jobs"
		create = "POST /v1/codeq/jobs"
		read   = "GET /v1/codeq/jobs/{id}"
		event  = "job.done"
	)
	cases := map[string]struct {
		part        string
		replacement string
		breaks      []string
	}{
		"a route is gone":  {"  /v1/codeq/health:", "", []string{"GET /v1/codeq/health"}},
		"a method is gone": {"    delete:", "", []string{"DELETE /v1/codeq/jobs/{id}"}},

		// A deprecation says that something will go, and not when.
		"a deprecated route is gone":              {"  /v1/codeq/old:", "", []string{"GET /v1/codeq/old"}},
		"a deprecated method is gone":             {"    put:", "", []string{"PUT /v1/codeq/jobs"}},
		"a deprecated parameter is gone":          {"name: page", "", []string{list}},
		"a deprecated field of a request is gone": {"urgent:", "", []string{create}},
		"a deprecated field of an answer is gone": {"required: [id, number, state]\n      properties:\n        id: {type: string}\n        number: {type: integer, deprecated: true}", "required: [id, state]\n      properties:\n        id: {type: string}", []string{list, create, read}},
		"a deprecated event is gone":              {"  job.over:", "", []string{"job.over"}},

		"a parameter is gone":              {"name: limit", "", []string{list}},
		"a parameter is required":          {"{name: limit, in: query,", "{name: limit, in: query, required: true,", []string{list}},
		"a parameter has a lower limit":    {"maximum: 100", "maximum: 10", []string{list}},
		"a parameter takes fewer values":   {"in: query, schema: {type: string, enum: [READY, DONE]}", "in: query, schema: {type: string, enum: [READY]}", []string{list}},
		"a parameter has another default":  {"default: 50", "default: 20", []string{list}},
		"a request needs a new field":      {"required: [command]\n              properties:", "required: [command, owner]\n              properties:\n                owner: {type: string}", []string{create}},
		"a request needs an old field":     {"required: [command]", "required: [command, priority]", []string{create}},
		"a field of a request is gone":     {"priority:", "", []string{create}},
		"a field of a request is shorter":  {"maxLength: 200", "maxLength: 100", []string{create}},
		"a field of a request has a rule":  {"maxLength: 200", "maxLength: 200, pattern: '^[a-z]*$'", []string{create}},
		"a field of a request is not null": {`type: [integer, "null"]`, "type: integer", []string{create}},
		"a field has another default":      {"default: 0", "default: 5", []string{create}},

		"a field of an answer is gone":           {"note:", "", []string{list, create, read}},
		"a field of an answer can be missing":    {"required: [id, number, state]", "required: [number, state]", []string{list, create, read}},
		"a field of an answer can be null":       {"note: {type: string}", `note: {type: [string, "null"]}`, []string{list, create, read}},
		"a field of an answer has another type":  {"note: {type: string}", "note: {type: integer}", []string{list, create, read}},
		"an error code is gone":                  {"[conflict, unavailable]", "[unavailable]", []string{create}},
		"a status is gone":                       {`"409":`, "", []string{create}},
		"a header of an answer is gone":          {"headers:", "", []string{create}},
		"the tokens are of another kind":         {"{type: http, scheme: bearer}", "{type: apiKey, in: header, name: X-Key}", []string{wholeAPI}},
		"an event has another name":              {"  job.done:", "  job.finished:", []string{event}},
		"a field of an event is gone":            {"result:", "", []string{event}},
		"a field of an event can be missing":     {"required: [id]", "required: []", []string{event}},
		"an event has fewer values":              {"[PASSED, FAILED]", "[PASSED]", []string{event}},
		"a header of an event is gone":           {"name: X-Try", "", []string{event}},
		"the signature of an event is gone":      {"name: X-Signature", "", []string{event}},
		"the signature of an event is a promise": {"in: header, required: true,", "in: header,", []string{event}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := checkEdited(t, tc.part, tc.replacement)
			if want := "has to name `" + strings.Join(tc.breaks, "`, `") + "`, and"; got.status != exitFailed || !strings.Contains(got.stderr, want) {
				t.Errorf("status %d, stdout %q, stderr\n%s\nwant a failure that %s", got.status, got.stdout, got.stderr, want)
			}
		})
	}
}

func TestWhatOnlyAdds(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ part, replacement string }{
		"a route":                        {"  /v1/codeq/health:", "  /v1/codeq/new: {get: {responses: {\"204\": {description: New.}}}}\n  /v1/codeq/health:"},
		"a method":                       {"    delete:", "    put: {responses: {\"204\": {description: New.}}}\n    delete:"},
		"a parameter":                    {"- {name: limit,", "- {name: owner, in: query, schema: {type: string}}\n        - {name: limit,"},
		"a value of a parameter":         {"in: query, schema: {type: string, enum: [READY, DONE]}", "in: query, schema: {type: string, enum: [READY, DONE, LOST]}"},
		"a higher limit of a parameter":  {"maximum: 100", "maximum: 1000"},
		"a field of a request":           {"priority:", "owner: {type: string}\n                priority:"},
		"a longer field of a request":    {"maxLength: 200", "maxLength: 255"},
		"a field that can be missing":    {"required: [command]", "required: []"},
		"a field of an answer":           {"note:", "owner: {type: string}\n        note:"},
		"a value in an answer":           {"state: {type: string, enum: [READY, DONE]}", "state: {type: string, enum: [READY, DONE, LOST]}"},
		"an error code":                  {"[conflict, unavailable]", "[conflict, unavailable, rate_limited]"},
		"a status":                       {`"409":`, "\"429\": {description: Too many.}\n        \"409\":"},
		"a header of an answer":          {"headers: {", "headers: {ETag: {schema: {type: string}}, "},
		"an event":                       {"  job.done:", "  job.new: {post: {responses: {\"204\": {description: New.}}}}\n  job.done:"},
		"a field of an event":            {"result:", "owner: {type: string}\n                result:"},
		"a required field of an event":   {"required: [id]\n              properties:", "required: [id, owner]\n              properties:\n                owner: {type: string}"},
		"a value of an event":            {"[PASSED, FAILED]", "[PASSED, FAILED, LOST]"},
		"a header of an event":           {"- {name: X-Try,", "- {name: X-New, in: header, schema: {type: string}}\n        - {name: X-Try,"},
		"a deprecated method":            {"delete: {", "delete: {deprecated: true, "},
		"a deprecated parameter":         {"{name: limit,", "{deprecated: true, name: limit,"},
		"a deprecated field":             {"priority: {", "priority: {deprecated: true, "},
		"a deprecated field of answers":  {"note: {", "note: {deprecated: true, "},
		"a deprecated field of an event": {"result: {", "result: {deprecated: true, "},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := checkEdited(t, tc.part, tc.replacement)
			// The tool has to see the change, or the case shows nothing.
			if got.status != exitOK || strings.Contains(got.stdout, "v0.5.16: 0;") || !strings.HasSuffix(got.stdout, "announced: 0\n") {
				t.Errorf("status %d, stdout %q, stderr\n%s\nwant changes that break nothing", got.status, got.stdout, got.stderr)
			}
		})
	}
}

// limits are the keywords for a limit, each with the type of a value that has it.
var limits = map[string]string{
	"maximum": "integer", "exclusiveMaximum": "integer", "maxLength": "string",
	"maxItems": "array", "maxContains": "array", "maxProperties": "object",
	"minimum": "integer", "exclusiveMinimum": "integer", "minLength": "string",
	"minItems": "array", "minContains": "array", "minProperties": "object",
}

// limitedPlaces are operations with each place for a value that can have a limit. The
// path has %s for the name of the limit, and the operation has it for the schema.
var limitedPlaces = map[string]string{
	"/answer/%s":           `{"get": {"responses": {"200": {"description": "", "content": {"application/json": {"schema": %s}}}}}}`,
	"/answer/field/%s":     `{"get": {"responses": {"200": {"description": "", "content": {"application/json": {"schema": {"properties": {"field": %s}}}}}}}}`,
	"/answer/header/%s":    `{"get": {"responses": {"200": {"description": "", "headers": {"X-Header": {"schema": %s}}}}}}`,
	"/request/%s":          `{"post": {"requestBody": {"content": {"application/json": {"schema": %s}}}, "responses": {"204": {"description": ""}}}}`,
	"/request/field/%s":    `{"post": {"requestBody": {"content": {"application/json": {"schema": {"properties": {"field": %s}}}}}, "responses": {"204": {"description": ""}}}}`,
	"/request/query/%s":    `{"get": {"parameters": [{"name": "query", "in": "query", "schema": %s}], "responses": {"204": {"description": ""}}}}`,
	"webhook:event.%s":     `{"post": {"requestBody": {"content": {"application/json": {"schema": %s}}}, "responses": {"204": {"description": ""}}}}`,
	"webhook:field.%s":     `{"post": {"requestBody": {"content": {"application/json": {"schema": {"properties": {"field": %s}}}}}, "responses": {"204": {"description": ""}}}}`,
	"webhook:in-header.%s": `{"post": {"parameters": [{"name": "X-Header", "in": "header", "schema": %s}], "responses": {"204": {"description": ""}}}}`,
}

// limitedAPI returns the document of an API with every limit in every place. All of
// them have the same number, or none has one when it is empty.
func limitedAPI(number string) string {
	paths := map[bool][]string{}
	for place, operation := range limitedPlaces {
		for limit, kind := range limits {
			schema := fmt.Sprintf(`{"type": %q, "contains": {"type": "string"}}`, kind)
			if number != "" {
				schema = fmt.Sprintf(`{"type": %q, "contains": {"type": "string"}, %q: %s}`, kind, limit, number)
			}
			name, webhook := strings.CutPrefix(fmt.Sprintf(place, limit), webhookPrefix)
			paths[webhook] = append(paths[webhook], fmt.Sprintf("%q: ", name)+fmt.Sprintf(operation, schema))
		}
	}
	return fmt.Sprintf(`{"openapi": "3.1.0", "info": {"title": "Limits", "version": "v1"}, "paths": {%s}, "webhooks": {%s}}`,
		strings.Join(paths[false], ", "), strings.Join(paths[true], ", "))
}

// A maximum may rise, also in an answer or an event. A request that the server took
// before still fits then, and a client counts only on the least that it gets.
func TestAMaximumMayRise(t *testing.T) {
	t.Parallel()
	const (
		largestSent  = "the most that a client may send"
		smallestSent = "the least that a client may send"
		largestGot   = "the most that a client gets"
		smallestGot  = "the least that a client gets"
	)
	kindOf := func(path, limit string) string {
		sent, largest := strings.HasPrefix(path, "/request/"), strings.Contains(strings.ToLower(limit), "max")
		switch {
		case sent && largest:
			return largestSent
		case sent:
			return smallestSent
		case largest:
			return largestGot
		default:
			return smallestGot
		}
	}
	cases := map[string]struct {
		before, after string
		breaks        []string
	}{
		"rises":   {"10", "20", []string{smallestSent}},
		"falls":   {"20", "10", []string{largestSent, smallestGot}},
		"is new":  {"", "10", []string{largestSent, smallestSent}},
		"is gone": {"10", "", []string{smallestGot}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFile(t, dir, "old.json", limitedAPI(tc.before))
			writeFile(t, dir, "new.json", limitedAPI(tc.after))
			var changes []apiChange
			report := runOasdiff(t, "changelog", "--format", "json", filepath.Join(dir, "old.json"), filepath.Join(dir, "new.json"))
			if err := json.Unmarshal([]byte(report), &changes); err != nil {
				t.Fatal(err)
			}
			seen := map[string]apiChange{}
			for _, c := range changes {
				seen[c.Path] = c
			}
			for place := range limitedPlaces {
				for limit := range limits {
					path := fmt.Sprintf(place, limit)
					change, kind := seen[path], kindOf(path, limit)
					if want := slices.Contains(tc.breaks, kind); change.ID == "" || change.breaks() != want {
						t.Errorf("%s, %s: the change %q breaks clients: %t; want %t", path, kind, change.ID, change.breaks(), want)
					}
				}
			}
		})
	}
}

// An entry that has no such name in the tool would judge nothing.
func TestTheContractJudgesChangesThatTheToolKnows(t *testing.T) {
	t.Parallel()
	var checks []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(runOasdiff(t, "checks", "changelog", "--format", "json")), &checks); err != nil {
		t.Fatal(err)
	}
	known := make(map[string]bool, len(checks))
	for _, c := range checks {
		known[c.ID] = true
	}
	for _, judged := range []map[string]bool{contract, webhookContract} {
		for _, id := range slices.Sorted(maps.Keys(judged)) {
			if !known[id] {
				t.Errorf("oasdiff has no change %s", id)
			}
		}
	}
}
