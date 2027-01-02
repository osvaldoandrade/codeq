// Package adminclient has the tests of the client in Go with a server that is a process.
package adminclient_test

import (
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

func TestMain(m *testing.M) { node.Main(m) }
