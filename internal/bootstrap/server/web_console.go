package server

import (
	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/server/http/console"
)

// registerConsole adds the web console when the configuration turns it on. It
// comes after every other route, because the console offers the views whose
// routes are there.
func registerConsole(app *Application) {
	if app.Config.Console.Enabled {
		console.New(buildinfo.Get().Version, app.Engine.Routes()).Register(app.Engine)
	}
}
