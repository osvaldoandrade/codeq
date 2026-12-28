package oldnames

import (
	"context"
	"log/slog"
	"sync"
)

// Page says what is different in the packages of v1. The path after /main/ is that of
// the file in the repository.
const Page = "https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md#from-the-names-before-v090"

// Warning tells the operator which tenants still have clients that use an old name, so
// that v1.0.0 surprises nobody. It logs one line for each tenant, because one for every
// stream would fill the log.
type Warning struct {
	told sync.Map // tenant ID -> true
}

// Log warns about tenantID, unless it has done so before. Call it once the token of the
// client is accepted: a stream that is refused does not depend on its name. route is what
// the stream is called in the log. The line has the tenant and nothing else of the client.
func (w *Warning) Log(ctx context.Context, logger *slog.Logger, route, tenantID string) {
	if _, told := w.told.LoadOrStore(tenantID, true); told {
		return
	}
	logger.WarnContext(ctx, "a client opens its stream by the name from before v0.9.0, which v1.0.0 removes: "+
		"build a program that uses the Go clients with v0.9.0 or later, and generate any other client from the .proto files of v1; "+
		"this warning comes once per start for each tenant; see docs/streams.md ("+Page+")",
		"event", "codeq_deprecated_stream", "route", route, "tenantId", tenantID)
}
