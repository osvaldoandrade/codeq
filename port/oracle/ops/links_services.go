package ops

import (
	"encoding/json"
	_ "unsafe" // for go:linkname

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The functions of the services and of the transports that no exported one shows
// the result of.

//go:linkname canonicalPayload github.com/osvaldoandrade/codeq/internal/server/http/tasks.canonicalPayload
func canonicalPayload(raw json.RawMessage) (string, error)

//go:linkname samePayload github.com/osvaldoandrade/codeq/internal/core/fanout.samePayload
func samePayload(left, right string) bool

//go:linkname fitsDouble github.com/osvaldoandrade/codeq/internal/services.fitsDouble
func fitsDouble(value any) bool

//go:linkname errInvalidResultJSON github.com/osvaldoandrade/codeq/internal/server/grpc/worker.errInvalidResultJSON
var errInvalidResultJSON *domain.Error
