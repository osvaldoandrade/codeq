package server

import (
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRouteListIsPrintedOnlyOnRequest(t *testing.T) {
	before := gin.Mode()
	t.Cleanup(func() { gin.SetMode(before) })
	for _, tc := range []struct{ name, variable, mode, want string }{
		{"nothing is set", "", gin.DebugMode, gin.ReleaseMode},
		{"somebody asks for the list", gin.DebugMode, gin.DebugMode, gin.DebugMode},
		{"a test has set its own mode", "", gin.TestMode, gin.TestMode},
	} {
		t.Setenv(gin.EnvGinMode, tc.variable)
		gin.SetMode(tc.mode)
		hideRouteList()
		if got := gin.Mode(); got != tc.want {
			t.Errorf("%s: gin runs in mode %q, want %q", tc.name, got, tc.want)
		}
	}
}
