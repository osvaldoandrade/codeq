//go:build browser

package console

import (
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

func TestMain(m *testing.M) { node.Main(m) }
