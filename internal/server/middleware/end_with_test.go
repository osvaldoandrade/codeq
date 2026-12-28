package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/gin-gonic/gin"
)

func TestARequestEndsWithTheOtherContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, end := range map[string]func(other, client context.CancelFunc){
		"the other one ends": func(other, _ context.CancelFunc) { other() },
		"the client leaves":  func(_, client context.CancelFunc) { client() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, other := context.WithCancel(t.Context())
				defer other()
				asked, client := context.WithCancel(t.Context())
				defer client()
				ended := false
				engine := gin.New()
				engine.GET("/", EndWith(ctx), func(c *gin.Context) {
					if err := c.Request.Context().Err(); err != nil {
						t.Errorf("the request has ended before: %v", err)
					}
					end(other, client)
					<-c.Request.Context().Done()
					ended = true
				})
				engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(asked, http.MethodGet, "/", nil))
				if !ended {
					t.Fatal("the handler did not run")
				}
			})
		})
	}
}
