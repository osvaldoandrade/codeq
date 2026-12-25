package raftstatus

import (
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
)

// TestOpenAPIHasTheFieldsOfTheTypes: the document of the HTTP API has the fields
// that this handler answers.
func TestOpenAPIHasTheFieldsOfTheTypes(t *testing.T) {
	openapi.API(t).CheckTypes(t, map[string]any{
		"RaftStatus": raftStatusResponse{},
		"RaftGroup":  raftGroupView{},
	})
}
