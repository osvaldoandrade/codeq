package ops

import (
	"time"
	_ "unsafe" // for go:linkname

	"github.com/gin-gonic/gin"

	_ "github.com/osvaldoandrade/codeq/internal/bootstrap/server" // has the functions
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// What the server puts its HTTP API together with.

//go:linkname declaredLimits github.com/osvaldoandrade/codeq/internal/bootstrap/server.declaredLimits
func declaredLimits(cfg *config.Config) limits.Limits

//go:linkname policyDefaults github.com/osvaldoandrade/codeq/internal/bootstrap/server.policyDefaults
func policyDefaults(cfg *config.Config) queuetopic.Policy

//go:linkname maxStreamMessageBytes github.com/osvaldoandrade/codeq/internal/bootstrap/server.maxStreamMessageBytes
func maxStreamMessageBytes(declared limits.Limits) int

//go:linkname newWebhookPolicy github.com/osvaldoandrade/codeq/internal/bootstrap/server.newWebhookPolicy
func newWebhookPolicy(cfg *config.Config) (*webhookpolicy.Policy, error)

//go:linkname answerPanic github.com/osvaldoandrade/codeq/internal/bootstrap/server.answerPanic
func answerPanic(c *gin.Context, recovered any)

//go:linkname errNoRoute github.com/osvaldoandrade/codeq/internal/bootstrap/server.errNoRoute
var errNoRoute *domain.Error

//go:linkname bindingClock github.com/osvaldoandrade/codeq/internal/server/middleware.bindingClock
var bindingClock func() time.Time
