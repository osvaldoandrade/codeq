package tasks

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestCreateHoldsCommandsToTheRule: a create under a name outside the rule is
// refused before it reaches the scheduler, alone and as an item of a batch.
func TestCreateHoldsCommandsToTheRule(t *testing.T) {
	create := func(command string) (single, batch *httptest.ResponseRecorder, created int) {
		var seen []string
		svc := taskIDRecorder(&seen, nil)
		item := map[string]any{keyCommand: command, keyPayload: 1}
		ctx, single := newTestContext(t, jsonBody(t, item))
		NewCreateTaskController(svc).Handle(ctx)
		ctx, batch = newTestContext(t, jsonBody(t, map[string]any{keyTasks: []any{item}}))
		NewBatchCreateTaskController(svc, testLimits).Handle(ctx)
		return single, batch, len(seen)
	}
	for _, command := range []string{"reports/daily", " reports", "-reports", "relatório", strings.Repeat("a", 201)} {
		single, batch, created := create(command)
		expectError(t, "create under "+command, single, domain.ErrInvalidCommand)
		if batch.Code != http.StatusOK || !strings.Contains(batch.Body.String(), `"error":"invalid_request"`) || created != 0 {
			t.Errorf("batch create under %q: %d %s, %d creates reached the scheduler", command, batch.Code, batch.Body, created)
		}
	}
	for _, command := range []string{string(domain.CmdGenerateMaster), "tenant.topic", "ws-1:job@7+x", strings.Repeat("a", 200)} {
		if single, batch, created := create(command); single.Code != http.StatusAccepted || strings.Contains(batch.Body.String(), `"error"`) || created != 2 {
			t.Errorf("create under %q: %d %s and %s", command, single.Code, single.Body, batch.Body)
		}
	}
}
