// Command server runs the codeQ service.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/pkg/server"
)

// Set by the linker:
//
//	-ldflags "-X main.version=... -X main.commit=... -X main.builtAt=..."
var version, commit, builtAt string

func main() {
	buildinfo.Stamp(version, commit, builtAt)
	fmt.Fprintln(os.Stderr, "[INFO] codeq-server", buildinfo.Get())
	if err := server.Run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "[ERROR]", err)
		os.Exit(1)
	}
}
