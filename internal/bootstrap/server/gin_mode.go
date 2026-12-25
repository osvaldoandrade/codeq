package server

import (
	"os"

	"github.com/gin-gonic/gin"
)

// hideRouteList keeps gin from printing every route at the start. In the mode
// gin starts in by itself it writes them to the standard output as plain text,
// between the JSON lines of the server and whatever logLevel says. Somebody who
// wants the list sets GIN_MODE=debug.
func hideRouteList() {
	if os.Getenv(gin.EnvGinMode) == "" && gin.Mode() == gin.DebugMode {
		gin.SetMode(gin.ReleaseMode)
	}
}
