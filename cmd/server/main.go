// Command server runs the codeQ service.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/osvaldoandrade/codeq/pkg/server"
)

func main() {
	if err := server.Run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "[ERROR]", err)
		os.Exit(1)
	}
}
