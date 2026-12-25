package tasks

import (
	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// respondError answers a failed request, see leaderforward.WriteError. Every
// handler of this package answers its failures with it.
func respondError(c *gin.Context, err error) { leaderforward.WriteError(c, err) }

var (
	errCommandRequired    = domain.ErrInvalidRequest.Withf("'command' is required")
	errInvalidIdempotency = domain.ErrInvalidRequest.Withf("invalid 'idempotencyKey' (it must not contain a NUL character)")
	errInvalidPayload     = domain.ErrInvalidRequest.Withf("invalid 'payload' (use one JSON value)")
	errPayloadRequired    = domain.ErrInvalidRequest.Withf("'payload' is required")
	errInvalidRunAt       = domain.ErrInvalidRequest.Withf("invalid 'runAt' (use RFC3339)")
	errInvalidDelay       = domain.ErrInvalidRequest.Withf("invalid 'delaySeconds' (must be >= 0)")
	errInvalidExpiresAt   = domain.ErrInvalidRequest.Withf("invalid 'expiresAt' (use RFC3339Nano)")
	errInvalidBefore      = domain.ErrInvalidRequest.Withf("invalid 'before' (use RFC3339)")
	errInvalidQuery       = domain.ErrInvalidRequest.Withf("invalid query string (percent-encode the values)")
)
