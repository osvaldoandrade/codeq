package tasks

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestOpenAPIHasTheFieldsOfTheTypes: the document of the HTTP API has the fields
// that these handlers read and answer, also the ones that no test sends.
func TestOpenAPIHasTheFieldsOfTheTypes(t *testing.T) {
	openapi.API(t).CheckTypes(t, map[string]any{
		"CreateTask":               createReq{},
		"CreateTasks":              batchCreateReq{},
		"CreatedTasks.results":     batchCreateResult{},
		"PublishMessage":           messageReq{},
		"CancelTask":               cancelReq{},
		"Cleanup":                  cleanupReq{},
		"SubmitResults":            batchSubmitReq{},
		"SubmitResults.results":    batchResultItem{},
		"SubmittedResults.results": batchSubmitResult{},
		"ClaimTask":                claimReq{},
		"ClaimTasks":               batchClaimReq{},
		"Heartbeat":                hbReq{},
		"LeaseExtended":            hbResp{},
		"LeaseKept":                progressResp{},
		"ReportProgress":           progressReq{},
		"Nack":                     nackReq{},
		"Nacked":                   nackResp{},
		"Defer":                    deferReq{},
		"Deferred":                 deferResp{},
		"Abandoned":                abandonResp{},
		"ChangeQueue":              changeQueueReq{},
		"QueuePause":               changeQueueResp{},
	})
}

// TestOpenAPIAllowsTheNamesOfTheServer: the document allows the names that the server
// takes, and no others. It tries each length around a bound and each character.
//
// The document has the length of a name in maxLength and never in the pattern. A longer
// name is an addition then, and not another pattern, of which nobody can tell whether it
// allows more.
func TestOpenAPIAllowsTheNamesOfTheServer(t *testing.T) {
	document := openapi.API(t)
	create := document.Find(http.MethodPost, "/v1/codeq/tasks")
	list := document.Find(http.MethodGet, "/v1/codeq/admin/queues/send/tasks")
	inBody := func(field string, value any) error {
		request := map[string]any{"command": "send", "payload": 1}
		request[field] = value
		data, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		return create.CheckRequest(nil, data)
	}
	rules := map[string]struct {
		document func(name string) error
		server   func(name string) bool
	}{
		"a command": {
			func(name string) error { return inBody("command", name) },
			func(name string) bool { return domain.ValidCommand(domain.Command(name)) },
		},
		"the ID of a task": {
			func(name string) error { return inBody("taskId", name) },
			domain.ValidTaskID,
		},
		"a concurrency key": {
			func(name string) error { return inBody("concurrencyKey", name) },
			func(name string) bool { return name != "" && domain.ValidateConcurrency(name, 0) == nil }, // without a name there is no key
		},
		"a key of the metadata": {
			func(name string) error { return inBody("metadata", map[string]string{name: "x"}) },
			func(name string) bool { return domain.ValidateMetadata(map[string]string{name: "x"}) == nil },
		},
		"a key that a listing asks for": {
			func(name string) error {
				return list.CheckRequest(url.Values{"state": {"ready"}, "metadata." + name: {"x"}}, nil)
			},
			func(name string) bool { return domain.ValidateMetadataFilter(map[string]string{name: "x"}) == nil },
		},
	}

	names := []string{"", "codeq.reserved"}
	for _, length := range []int{1, 2, 63, 64, 65, 127, 128, 129, 199, 200, 201, 300} {
		names = append(names, strings.Repeat("a", length))
	}
	for char := rune(0); char < 0x180; char++ {
		c := string(char)
		names = append(names, c, "a"+c, "a"+c+"a")
	}
	for rule, is := range rules {
		taken := 0
		for _, name := range names {
			err, takes := is.document(name), is.server(name)
			if takes != (err == nil) {
				t.Errorf("%s: the server takes %.80q (%d characters): %t; the document says %v", rule, name, len(name), takes, err)
			}
			if takes {
				taken++
			}
		}
		if taken < 100 || taken == len(names) {
			t.Errorf("%s: the server takes %d of the %d names, which shows little", rule, taken, len(names))
		}
	}
}
