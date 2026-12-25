package server

import (
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	raftstatushttp "github.com/osvaldoandrade/codeq/internal/server/http/raftstatus"
	scheduleshttp "github.com/osvaldoandrade/codeq/internal/server/http/schedules"
	subscriptionshttp "github.com/osvaldoandrade/codeq/internal/server/http/subscriptions"
	taskshttp "github.com/osvaldoandrade/codeq/internal/server/http/tasks"
	topicshttp "github.com/osvaldoandrade/codeq/internal/server/http/topics"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
)

// SetupMappings registers every route of the HTTP API.
func SetupMappings(app *Application) {
	registerRaftReadiness(app)
	registerHealth(app)
	app.Engine.GET("/metrics", gin.WrapH(promhttp.Handler()))

	v1 := app.Engine.Group("/v1/codeq")
	producer := v1.Group("", middleware.AuthMiddleware(app.ProducerValidator, app.Config))
	worker := v1.Group("", middleware.WorkerAuthMiddleware(app.WorkerValidator, app.ProducerValidator, app.Config))
	anyAuth := v1.Group("", middleware.AnyAuthMiddleware(app.WorkerValidator, app.ProducerValidator, app.Config))
	// The body limit runs after authentication, the binding route allow-list
	// and worker scope checks, and before leader forwarding, so every node
	// applies it itself.
	declared := declaredLimits(app.Config)
	payload, control := middleware.LimitBody(declared.MaxBodyBytes), middleware.LimitBody(maxControlBodyBytes)
	// Leader forwarding (platform ADR-0022 C1.5) runs after the checks above
	// and before rate limiting and the controller, so a follower never
	// forwards an unauthenticated request and the leader counts the request
	// once.
	fwd := app.LeaderForward
	{
		producer.POST("/tasks", payload, fwd.Single(), middleware.RateLimitProducer(app.RateLimiter, app.Config), taskshttp.NewCreateTaskController(app.Scheduler).Handle)
		producer.POST("/tasks/batch", payload, fwd.Batch(), middleware.RateLimitProducer(app.RateLimiter, app.Config), taskshttp.NewBatchCreateTaskController(app.Scheduler, declared).Handle)

		worker.POST("/tasks/claim", middleware.RequireWorkerScope("codeq:claim"), control, fwd.Claim(), middleware.RateLimitWorkerClaim(app.RateLimiter, app.Config), taskshttp.NewClaimTaskController(app.Scheduler).Handle)
		worker.POST("/tasks/claim/batch", middleware.RequireWorkerScope("codeq:claim"), control, fwd.Batch(), middleware.RateLimitWorkerClaim(app.RateLimiter, app.Config), taskshttp.NewBatchClaimTaskController(app.Scheduler, declared).Handle)
		worker.POST("/tasks/:id/heartbeat", middleware.RequireWorkerScope("codeq:heartbeat"), control, fwd.Single(), taskshttp.NewHeartbeatController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/progress", middleware.RequireWorkerScope("codeq:heartbeat"), control, fwd.Single(), taskshttp.NewProgressController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/abandon", middleware.RequireWorkerScope("codeq:abandon"), control, fwd.Single(), taskshttp.NewAbandonController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/nack", middleware.RequireWorkerScope("codeq:nack"), control, fwd.Single(), taskshttp.NewNackController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/defer", middleware.RequireWorkerScope("codeq:nack"), control, fwd.Single(), taskshttp.NewDeferController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/result", middleware.RequireWorkerScope("codeq:result"), payload, fwd.Single(), taskshttp.NewSubmitResultController(app.Results).Handle)
		worker.POST("/tasks/batch/results", middleware.RequireWorkerScope("codeq:result"), payload, fwd.Batch(), taskshttp.NewBatchSubmitResultController(app.Results, declared).Handle)
		worker.POST("/workers/subscriptions", middleware.RequireWorkerScope("codeq:subscribe"), control, subscriptionshttp.NewCreateSubscriptionController(app.Subs).Handle)
		worker.POST("/workers/subscriptions/:id/heartbeat", middleware.RequireWorkerScope("codeq:subscribe"), control, subscriptionshttp.NewHeartbeatSubscriptionController(app.Subs).Handle)

		anyAuth.GET("/tasks/:id", taskshttp.NewGetTaskController(app.Scheduler).Handle)
		anyAuth.GET("/tasks/:id/result", taskshttp.NewGetResultController(app.Results).Handle)

		// Raft status — local-node view of per-shard leadership.
		// Public (anyAuth) so ops tooling and Prometheus scrapers
		// can poll without an admin token. The payload reveals no
		// task data, only routing metadata (peer IDs + bind addrs).
		anyAuth.GET("/raft/status", raftstatushttp.NewRaftStatusController(adaptRaftGroups(app.RaftGroups)).Handle)

		admin := producer.Group("/admin", middleware.RequireAdmin())
		topicAdmin := producer.Group("/admin", middleware.RequireTopicAdmin())
		topicService := app.Topics
		if topicService == nil {
			topicService = topicsapp.NewUnavailableService("topic service not configured")
		}
		topicHandler := topicshttp.NewHandler(topicService)
		topicAdmin.PUT("/topics/:topicName", control, fwd.Single(), topicHandler.Upsert)
		topicAdmin.GET("/topics/:topicName", topicHandler.Get)
		topicAdmin.DELETE("/topics/:topicName", control, fwd.Single(), topicHandler.Delete)
		scheduleService := app.Schedules
		if scheduleService == nil {
			scheduleService = schedulesapp.NewUnavailableService("schedule service not configured")
		}
		scheduleHandler := scheduleshttp.NewHandler(scheduleService)
		admin.PUT("/schedules/:name", control, fwd.Single(), scheduleHandler.Upsert)
		admin.GET("/schedules/:name", scheduleHandler.Get)
		admin.GET("/schedules", scheduleHandler.List)
		admin.DELETE("/schedules/:name", control, fwd.Single(), scheduleHandler.Delete)
		admin.GET("/queues", taskshttp.NewQueuesAdminController(app.Scheduler).Handle)
		admin.GET("/queues/:command/tasks", taskshttp.NewListTasksController(app.Scheduler).Handle)
		// Dead-letter administration (ADR 0009). By-ID writes forward like
		// any single-task write; the bulk requeue is gated like a batch.
		admin.POST("/tasks/:id/requeue", control, fwd.Single(), taskshttp.NewRequeueTaskController(app.Scheduler).Handle)
		admin.DELETE("/tasks/:id", control, fwd.Single(), taskshttp.NewDeleteTaskController(app.Scheduler).Handle)
		admin.POST("/queues/:command/dlq/requeue", control, fwd.Batch(), taskshttp.NewRequeueDLQController(app.Scheduler).Handle)
		topicAdmin.GET("/queues/:command", taskshttp.NewQueueStatsController(app.Scheduler).Handle)

		// Cleanup of the caller tenant's finished tasks past retention.
		admin.POST("/tasks/cleanup", control, fwd.Batch(), middleware.RateLimitAdminCleanup(app.RateLimiter, app.Config), taskshttp.NewCleanupExpiredController(app.Scheduler).Handle)
	}
}

// adaptRaftGroups converts the RaftGroupStatus slice to the controllers
// package's mirror interface. Both have the same method set so the
// conversion is a no-op wrapper.
func adaptRaftGroups(in []RaftGroupStatus) []raftstatushttp.RaftGroupStatus {
	if len(in) == 0 {
		return nil
	}
	out := make([]raftstatushttp.RaftGroupStatus, len(in))
	for i, g := range in {
		out[i] = g
	}
	return out
}
