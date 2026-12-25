// Command custom-auth is a codeQ server with an authentication provider of
// its own compiled in. It is the program that ../custom-auth-plugin.md walks
// through: it uses only the public packages, as a program in another module
// would.
//
// The provider is selected by the configuration, like the built-in ones:
//
//	PRODUCER_AUTH_PROVIDER=apikey
//	PRODUCER_AUTH_CONFIG='{"keys":{"producer-key":{"subject":"billing","tenant":"acme"}}}'
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/server"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "[ERROR]", err)
		os.Exit(1)
	}
}

// run registers the provider and serves until ctx ends or the process is
// told to stop. Everything else is the stock server: the same configuration,
// the same routes and the same shutdown as cmd/server.
func run(ctx context.Context, opts ...server.Option) error {
	auth.RegisterProvider(providerName, newAPIKeyValidator)
	return server.Run(ctx, opts...)
}
