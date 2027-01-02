package ops

import (
	"sync/atomic"
	_ "unsafe" // for go:linkname

	_ "github.com/osvaldoandrade/codeq/internal/observability/metrics" // has the functions
)

// bound begins like the type of the same name there, which is never copied.
type bound struct {
	max atomic.Int64
}

//go:linkname newBound github.com/osvaldoandrade/codeq/internal/observability/metrics.newBound
func newBound(label string) *bound

//go:linkname labelIn github.com/osvaldoandrade/codeq/internal/observability/metrics.(*bound).label
func labelIn(b *bound, value string) string
