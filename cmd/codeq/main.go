// Command codeq is the codeQ command-line client.
package main

import (
	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/cli"
)

// Set by the linker:
//
//	-ldflags "-X main.version=... -X main.commit=... -X main.builtAt=..."
var version, commit, builtAt string

func main() {
	buildinfo.Stamp(version, commit, builtAt)
	cli.Execute()
}
