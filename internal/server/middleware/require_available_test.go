package middleware

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestRequireAvailable: the requests of a cluster that is not ready end before the
// next handler, which is the one that sends them to the leader. The guard asks each
// time, so the route opens without a restart.
func TestRequireAvailable(t *testing.T) {
	var missing error = domain.ErrFeatureUnavailable.Withf("a member runs the previous release")
	guard := RequireAvailable(func() error { return missing })
	rec, reached := behind(t, guard, &config.Config{}, producerWith(), "", nil)
	if reached || rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "a member runs the previous release") {
		t.Fatalf("not ready: %d %s, passed on: %v; want 503 and the reason", rec.Code, rec.Body.String(), reached)
	}
	missing = nil
	if rec, reached = behind(t, guard, &config.Config{}, producerWith(), "", nil); !reached {
		t.Fatalf("ready: %d %s, want the request passed on", rec.Code, rec.Body.String())
	}
}

// When asks each time as well, and a request goes on without the handler while the
// answer is no.
func TestWhen(t *testing.T) {
	holds := false
	guard := When(func() bool { return holds }, func(c *gin.Context) { c.AbortWithStatus(http.StatusTeapot) })
	if rec, reached := behind(t, guard, &config.Config{}, producerWith(), "", nil); !reached {
		t.Fatalf("it does not hold: %d, want the request passed on", rec.Code)
	}
	holds = true
	if rec, reached := behind(t, guard, &config.Config{}, producerWith(), "", nil); reached || rec.Code != http.StatusTeapot {
		t.Fatalf("it holds: %d, passed on: %v; want the answer of the handler", rec.Code, reached)
	}
}
