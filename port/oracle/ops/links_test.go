package ops

import (
	"time"
	_ "unsafe" // for go:linkname
)

// recordRetry separates two rounds in which the members of a new cluster are asked who they are.
//
//go:linkname recordRetry github.com/osvaldoandrade/codeq/internal/bootstrap/server.recordRetry
var recordRetry time.Duration
