package server

import (
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/controllers"
	"github.com/osvaldoandrade/codeq/internal/middleware"
	scheduleshttp "github.com/osvaldoandrade/codeq/internal/server/http/schedules"
	topicshttp "github.com/osvaldoandrade/codeq/internal/server/http/topics"
)

func SetupMappings(app *Application) {
	registerRaftReadiness(app)
	app.Engine.GET("/metrics", gin.WrapH(promhttp.Handler()))

	v1 := app.Engine.Group("/v1/codeq")
	producer := v1.Group("", middleware.AuthMiddleware(app.ProducerValidator, app.Config))
	worker := v1.Group("", middleware.WorkerAuthMiddleware(app.WorkerValidator, app.ProducerValidator, app.Config))
	anyAuth := v1.Group("", middleware.AnyAuthMiddleware(app.WorkerValidator, app.ProducerValidator, app.Config))
	// Leader forwarding (platform ADR-0022 C1.5) runs after authentication,
	// the binding route allow-list and worker scope checks, and before rate
	// limiting and the controller, so a follower never forwards an
	// unauthenticated request and the leader counts the request once.
	fwd := app.LeaderForward
	{
		producer.POST("/tasks", fwd.Single(), middleware.RateLimitProducer(app.RateLimiter, app.Config), controllers.NewCreateTaskController(app.Scheduler).Handle)
		producer.POST("/tasks/batch", fwd.Batch(), middleware.RateLimitProducer(app.RateLimiter, app.Config), controllers.NewBatchCreateTaskController(app.Scheduler).Handle)

		worker.POST("/tasks/claim", middleware.RequireWorkerScope("codeq:claim"), fwd.Claim(), middleware.RateLimitWorkerClaim(app.RateLimiter, app.Config), controllers.NewClaimTaskController(app.Scheduler).Handle)
		worker.POST("/tasks/claim/batch", middleware.RequireWorkerScope("codeq:claim"), fwd.Batch(), middleware.RateLimitWorkerClaim(app.RateLimiter, app.Config), controllers.NewBatchClaimTaskController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/heartbeat", middleware.RequireWorkerScope("codeq:heartbeat"), fwd.Single(), controllers.NewHeartbeatController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/progress", middleware.RequireWorkerScope("codeq:heartbeat"), fwd.Single(), controllers.NewProgressController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/abandon", middleware.RequireWorkerScope("codeq:abandon"), fwd.Single(), controllers.NewAbandonController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/nack", middleware.RequireWorkerScope("codeq:nack"), fwd.Single(), controllers.NewNackController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/result", middleware.RequireWorkerScope("codeq:result"), fwd.Single(), controllers.NewSubmitResultController(app.Results).Handle)
		worker.POST("/tasks/batch/results", middleware.RequireWorkerScope("codeq:result"), fwd.Batch(), controllers.NewBatchSubmitResultController(app.Results).Handle)
		worker.POST("/workers/subscriptions", middleware.RequireWorkerScope("codeq:subscribe"), controllers.NewCreateSubscriptionController(app.Subs).Handle)
		worker.POST("/workers/subscriptions/:id/heartbeat", middleware.RequireWorkerScope("codeq:subscribe"), controllers.NewHeartbeatSubscriptionController(app.Subs).Handle)

		anyAuth.GET("/tasks/:id", controllers.NewGetTaskController(app.Scheduler).Handle)
		anyAuth.GET("/tasks/:id/result", controllers.NewGetResultController(app.Results).Handle)

		// Raft status — local-node view of per-shard leadership.
		// Public (anyAuth) so ops tooling and Prometheus scrapers
		// can poll without an admin token. The payload reveals no
		// task data, only routing metadata (peer IDs + bind addrs).
		anyAuth.GET("/raft/status", controllers.NewRaftStatusController(adaptRaftGroups(app.RaftGroups)).Handle)

		admin := producer.Group("/admin", middleware.RequireAdmin())
		topicAdmin := producer.Group("/admin", middleware.RequireTopicAdmin())
		topicService := app.Topics
		if topicService == nil {
			topicService = topicsapp.NewUnavailableService("topic service not configured")
		}
		topicHandler := topicshttp.NewHandler(topicService)
		topicAdmin.PUT("/topics/:topicName", fwd.Single(), topicHandler.Upsert)
		topicAdmin.GET("/topics/:topicName", topicHandler.Get)
		topicAdmin.DELETE("/topics/:topicName", fwd.Single(), topicHandler.Delete)
		scheduleService := app.Schedules
		if scheduleService == nil {
			scheduleService = schedulesapp.NewUnavailableService("schedule service not configured")
		}
		scheduleHandler := scheduleshttp.NewHandler(scheduleService)
		admin.PUT("/schedules/:name", fwd.Single(), scheduleHandler.Upsert)
		admin.GET("/schedules/:name", scheduleHandler.Get)
		admin.GET("/schedules", scheduleHandler.List)
		admin.DELETE("/schedules/:name", fwd.Single(), scheduleHandler.Delete)
		admin.GET("/queues", controllers.NewQueuesAdminController(app.Scheduler).Handle)
		admin.GET("/queues/:command/tasks", controllers.NewListTasksController(app.Scheduler).Handle)
		// Dead-letter administration (ADR 0009). By-ID writes forward like
		// any single-task write; the bulk requeue is gated like a batch.
		admin.POST("/tasks/:id/requeue", fwd.Single(), controllers.NewRequeueTaskController(app.Scheduler).Handle)
		admin.DELETE("/tasks/:id", fwd.Single(), controllers.NewDeleteTaskController(app.Scheduler).Handle)
		admin.POST("/queues/:command/dlq/requeue", fwd.Batch(), controllers.NewRequeueDLQController(app.Scheduler).Handle)
		topicAdmin.GET("/queues/:command", controllers.NewQueueStatsController(app.Scheduler).Handle)

		// Novo: limpeza administrativa de tasks expiradas no índice Z
		admin.POST("/tasks/cleanup", middleware.RateLimitAdminCleanup(app.RateLimiter, app.Config), controllers.NewCleanupExpiredController(app.Scheduler).Handle)
	}
}

// adaptRaftGroups converts the public app.RaftGroupStatus slice to the
// controllers package's mirror interface. Both have the same method
// set so the conversion is a no-op wrapper.
func adaptRaftGroups(in []RaftGroupStatus) []controllers.RaftGroupStatus {
	if len(in) == 0 {
		return nil
	}
	out := make([]controllers.RaftGroupStatus, len(in))
	for i, g := range in {
		out[i] = g
	}
	return out
}
