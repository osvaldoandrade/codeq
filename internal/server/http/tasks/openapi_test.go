package tasks

import (
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
)

// TestOpenAPIHasTheFieldsOfTheTypes: the document of the HTTP API has the fields
// that these handlers read and answer, also the ones that no test sends.
func TestOpenAPIHasTheFieldsOfTheTypes(t *testing.T) {
	openapi.API(t).CheckTypes(t, map[string]any{
		"CreateTask":               createReq{},
		"CreateTasks":              batchCreateReq{},
		"CreatedTasks.results":     batchCreateResult{},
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
