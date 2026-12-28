package cluster

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
)

// The tests of the server hold the document of the HTTP API to a server without
// Raft, which refuses every request about the members of a cluster. So the ones
// that need an answer are here.

// ofMembers returns the operations about the members of a cluster. A backup is about
// what they store, and has a handler of its own.
func ofMembers(t *testing.T) []*openapi.Operation {
	t.Helper()
	var found []*openapi.Operation
	for _, o := range openapi.API(t).Operations {
		if strings.HasPrefix(o.Path, "/v1/codeq/admin/cluster/") && o.ID != "takeBackup" {
			found = append(found, o)
		}
	}
	if len(found) != 4 {
		t.Fatalf("the document has %d operations about the members, want 4", len(found))
	}
	return found
}

func TestOpenAPIHasTheFieldsOfTheTypes(t *testing.T) {
	openapi.API(t).CheckTypes(t, map[string]any{
		"Members":         membership.Overview{},
		"MembersOfGroup":  membership.GroupOverview{},
		"MemberOfGroup":   membership.MemberOverview{},
		"Member":          membership.Member{},
		"ChangedMember":   membership.Outcome{},
		"PlannedRecovery": membership.Planned{},
	})
}

// everything is an overview with every field, and every value of an enum.
func everything() membership.Overview {
	since, applied := int64(12), uint64(4711)
	planned := &membership.Planned{Restart: "n1", Lost: []string{"n2"}, Stay: []string{"n1", "n3"}}
	return membership.Overview{
		Cluster: "c", Recovery: planned, Awaited: []string{"n3"},
		Leftover: []membership.Member{{ID: "n5", RaftAddr: "host-5:7000", HTTPAddr: "http://host-5"}},
		Groups: []membership.GroupOverview{{Leader: "n1", Members: []membership.MemberOverview{
			{ID: "n1", RaftAddr: "host-1:7000", Suffrage: membership.Voter, Leader: true, LastContactMs: &since, AppliedIndex: &applied},
			{ID: "n4", RaftAddr: "host-4:7000", Suffrage: membership.NonVoter, Problem: "it has not answered"},
		}}},
	}
}

// A request is accepted with every example of its body, and every success that the
// document names has been seen.
func TestOpenAPIExamplesAreAccepted(t *testing.T) {
	overview := everything()
	routes := routesOf(t, &fakeService{overview: &overview})
	stalled := routesOf(t, &fakeService{lost: true, restart: "n1"})
	for _, o := range ofMembers(t) {
		path := strings.Replace(o.Path, "{id}", "n4", 1)
		bodies := map[string]any{"no body": nil}
		if o.Request != nil {
			bodies = maps.Clone(o.Request.Examples)
			if !o.Request.Required {
				bodies["no body"] = nil
			}
		}
		for name, body := range bodies {
			raw := ""
			if body != nil {
				encoded, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				raw = string(encoded)
			}
			if rec := send(routes, o.Method, path, raw); rec.Code != http.StatusOK {
				t.Errorf("%s with the example %q: %d %s", o.ID, name, rec.Code, rec.Body)
			}
		}
		if o.Method == http.MethodDelete {
			send(stalled, o.Method, path+"?force=true", "")
		}
		for status := range o.Responses {
			if status < http.StatusMultipleChoices && !routes.Saw(o, status) && !stalled.Saw(o, status) {
				t.Errorf("%s has not answered %d", o.ID, status)
			}
		}
	}
}

// The server refuses a wrong value of every parameter, a request without the body that
// it needs, and a field that it does not know, as the document says.
func TestOpenAPISaysWhatIsRefused(t *testing.T) {
	const unknown = "noSuchField"
	routes := routesOf(t, &fakeService{})
	for _, o := range ofMembers(t) {
		path := strings.Replace(o.Path, "{id}", "n4", 1)
		for _, p := range o.Parameters {
			if p.In != "query" {
				continue
			}
			if rec := send(routes, o.Method, path+"?"+url.Values{p.Name: {"?"}}.Encode(), newMember); rec.Code != http.StatusBadRequest {
				t.Errorf("%s has the parameter %s, and the server does not read it: %d %s", o.ID, p.Name, rec.Code, rec.Body)
			}
		}
		if o.Request == nil {
			continue
		}
		if rec := send(routes, o.Method, path, ""); (rec.Code == http.StatusBadRequest) != o.Request.Required {
			t.Errorf("%s: the document requires a body: %t; the server answers a request without one with %d %s", o.ID, o.Request.Required, rec.Code, rec.Body)
		}
		for name, example := range o.Request.Examples {
			fields, _ := example.(map[string]any)
			body := maps.Clone(fields)
			body[unknown] = "x"
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			if rec := send(routes, o.Method, path, string(raw)); rec.Code != http.StatusBadRequest || o.Request.Schema.Validate(any(body)) == nil {
				t.Errorf("%s with the example %q and an unknown field: %d %s, and the schema says %v", o.ID, name, rec.Code, rec.Body, o.Request.Schema.Validate(any(body)))
			}
		}
	}
}
