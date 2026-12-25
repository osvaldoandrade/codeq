package server

import (
	"time"

	"github.com/gin-gonic/gin"

	subscriptionshttp "github.com/osvaldoandrade/codeq/internal/server/http/subscriptions"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// workerSubscriptionsPage says what a worker does instead of subscribing. Every
// v0.8 server sends its clients there, so the page outlives the routes.
const workerSubscriptionsPage = "https://github.com/osvaldoandrade/codeq/blob/main/docs/worker-subscriptions.md"

// workerSubscriptionsDeprecated is the day ADR 0025 settled that the routes go
// away. It is written down here and not taken from the build, so that all nodes
// of a cluster give the same date.
var workerSubscriptionsDeprecated = time.Date(2026, time.December, 25, 0, 0, 0, 0, time.UTC)

// mapWorkerSubscriptions registers the routes of the queue-ready subscriptions.
// They are deprecated (ADR 0025): a claim that waits and a worker stream get a
// task as soon as it is there, and v0.9.0 removes the routes. Until then they
// work as they did, and every answer says that they go away.
func mapWorkerSubscriptions(v1 *gin.RouterGroup, app *Application, limitBody gin.HandlerFunc) {
	subscriptions := v1.Group("/workers/subscriptions",
		middleware.Deprecated(workerSubscriptionsDeprecated, workerSubscriptionsPage),
		middleware.WorkerAuthMiddleware(app.WorkerValidator, app.ProducerValidator),
		middleware.RequireWorkerScope(auth.ScopeSubscribe),
		middleware.WarnFirstUse(app.Logger, "a worker subscribes to queue-ready calls, which are deprecated and which v0.9.0 removes: "+
			"let your workers claim with waitSeconds or open a worker stream; this warning comes once per start; "+
			"see docs/worker-subscriptions.md ("+workerSubscriptionsPage+")"),
		limitBody)
	subscriptions.POST("", subscriptionshttp.NewCreateSubscriptionController(app.Subs).Handle)
	subscriptions.POST("/:id/heartbeat", subscriptionshttp.NewHeartbeatSubscriptionController(app.Subs).Handle)
}
