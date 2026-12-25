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
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/server"
)

// main registers the provider and hands over to the stock server: the same
// configuration, the same --validate flag, the same routes and the same
// shutdown as cmd/server.
func main() {
	register()
	server.Main()
}

func register() { auth.RegisterProvider(providerName, newAPIKeyValidator) }
