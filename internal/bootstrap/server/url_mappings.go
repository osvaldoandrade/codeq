package server

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/download"
	audithttp "github.com/osvaldoandrade/codeq/internal/server/http/audit"
	backuphttp "github.com/osvaldoandrade/codeq/internal/server/http/backup"
	callbackshttp "github.com/osvaldoandrade/codeq/internal/server/http/callbacks"
	clusterhttp "github.com/osvaldoandrade/codeq/internal/server/http/cluster"
	raftstatushttp "github.com/osvaldoandrade/codeq/internal/server/http/raftstatus"
	scheduleshttp "github.com/osvaldoandrade/codeq/internal/server/http/schedules"
	taskshttp "github.com/osvaldoandrade/codeq/internal/server/http/tasks"
	topicshttp "github.com/osvaldoandrade/codeq/internal/server/http/topics"
	whoamihttp "github.com/osvaldoandrade/codeq/internal/server/http/whoami"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// SetupMappings registers every route of the HTTP API, and the web console when
// it is turned on.
func SetupMappings(app *Application) {
	registerRaftReadiness(app)
	registerHealth(app)
	app.Engine.GET("/metrics", gin.WrapH(metricsHandler(app.Metrics)))

	// These answer on a node that is no member of its cluster too.
	unattached := app.Engine.Group("/v1/codeq")
	v1 := unattached.Group("", requireMember(app.CheckServing))
	producer := v1.Group("", middleware.AuthMiddleware(app.ProducerValidator, app.Config))
	worker := v1.Group("", middleware.WorkerAuthMiddleware(app.WorkerValidator, app.ProducerValidator), middleware.NameWorker(app.WorkerNames))
	anyToken := middleware.AnyAuthMiddleware(app.WorkerValidator, app.ProducerValidator, app.Config)
	anyAuth := v1.Group("", anyToken)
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
	limitCreate := middleware.RateLimit(app.RateLimits, ratelimit.CreateTask)
	limitClaim := middleware.RateLimit(app.RateLimits, ratelimit.Claim)
	// The audit trail records what administrators write, each request under the
	// action that adminActions gives its route.
	trail := app.Audit
	if trail == nil {
		trail = auditapp.NewUnavailable("audit trail not configured")
	}
	audited := audithttp.Record(trail, adminActions)
	{
		producer.POST("/tasks", payload, fwd.Single(), limitCreate, taskshttp.NewCreateTaskController(app.Scheduler).Handle)
		producer.POST("/tasks/batch", payload, fwd.Batch(), limitCreate, taskshttp.NewBatchCreateTaskController(app.Scheduler, declared).Handle)
		// A publish is the create of a topic: the same producers may use it, and
		// the same limits hold for it.
		producer.POST("/topics/:topicName/publish", middleware.RequireAvailable(app.Messages.Available), payload, fwd.Publish(), middleware.RateLimit(app.RateLimits, ratelimit.Publish), taskshttp.NewPublishController(app.Messages).Handle)
		// Whoever may create a task may cancel it, so the handler decides once
		// it knows the command; codeq:tasks:cancel opens the other commands. The
		// cancel of a token with that scope is in the audit trail, and a producer
		// who withdraws a task of its own is not.
		producer.POST("/tasks/:id/cancel", middleware.IfScope(auth.ScopeTasksCancel, audited), middleware.RequireAvailable(app.Scheduler.CancellationAvailable), control, fwd.Single(), middleware.RateLimit(app.RateLimits, ratelimit.CancelTask), taskshttp.NewCancelTaskController(app.Scheduler).Handle)

		worker.POST("/tasks/claim", middleware.RequireWorkerScope("codeq:claim"), control, fwd.Claim(), limitClaim, taskshttp.NewClaimTaskController(app.Scheduler).Handle)
		worker.POST("/tasks/claim/batch", middleware.RequireWorkerScope("codeq:claim"), control, fwd.Claim(), limitClaim, taskshttp.NewBatchClaimTaskController(app.Scheduler, declared).Handle)
		worker.POST("/tasks/:id/heartbeat", middleware.RequireWorkerScope("codeq:heartbeat"), control, fwd.Single(), taskshttp.NewHeartbeatController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/progress", middleware.RequireWorkerScope("codeq:heartbeat"), control, fwd.Single(), taskshttp.NewProgressController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/abandon", middleware.RequireWorkerScope("codeq:abandon"), control, fwd.Single(), taskshttp.NewAbandonController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/nack", middleware.RequireWorkerScope("codeq:nack"), control, fwd.Single(), taskshttp.NewNackController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/defer", middleware.RequireWorkerScope("codeq:nack"), control, fwd.Single(), taskshttp.NewDeferController(app.Scheduler).Handle)
		worker.POST("/tasks/:id/result", middleware.RequireWorkerScope("codeq:result"), payload, fwd.Single(), taskshttp.NewSubmitResultController(app.Results).Handle)
		worker.POST("/tasks/batch/results", middleware.RequireWorkerScope("codeq:result"), payload, fwd.Batch(), taskshttp.NewBatchSubmitResultController(app.Results, declared).Handle)

		anyAuth.GET("/tasks/:id", taskshttp.NewGetTaskController(app.Scheduler).Handle)
		anyAuth.GET("/tasks/:id/result", taskshttp.NewGetResultController(app.Results).Handle)

		// Raft status — local-node view of per-shard leadership.
		// Public (any token) so ops tooling and Prometheus scrapers
		// can poll without an admin token. The payload reveals no
		// task data, only routing metadata (peer IDs + bind addrs).
		unattached.GET("/raft/status", anyToken, raftstatushttp.NewRaftStatusController(adaptRaftGroups(app.RaftGroups)).Handle)

		// What the token of the request says, for every valid token. The web
		// console asks this first, and an operator can need it on a node that
		// waits for its cluster.
		unattached.GET("/whoami", middleware.AnyTokenMiddleware(app.ProducerValidator, app.WorkerValidator), whoamihttp.Handle)

		// The administrative routes, one group per scope that opens them, so
		// a route cannot be added without choosing its scope. An administrator
		// holds every scope but codeq:operator. docs/security/scopes.md is the
		// same table for clients. Every group is behind the audit trail.
		admin := func(scope gin.HandlerFunc) *gin.RouterGroup { return producer.Group("/admin", scope, audited) }

		topics := admin(middleware.RequireScope(auth.ScopeTopicsManage))
		topicService := app.Topics
		if topicService == nil {
			topicService = topicsapp.NewUnavailableService("topic service not configured")
		}
		topicHandler := topicshttp.NewHandler(topicService)
		topics.PUT("/topics/:topicName", control, fwd.Single(), topicHandler.Upsert)
		topics.DELETE("/topics/:topicName", control, fwd.Single(), topicHandler.Delete)

		// The subscriptions of a topic (ADR 0025) belong to whoever manages the
		// topic.
		subscribable := middleware.RequireAvailable(app.TopicSubscriptions.Available)
		subscriptionHandler := topicshttp.NewSubscriptionHandler(app.TopicSubscriptions)
		topics.PUT("/topics/:topicName/subscriptions/:name", subscribable, control, fwd.Single(), subscriptionHandler.Upsert)
		topics.DELETE("/topics/:topicName/subscriptions/:name", subscribable, middleware.QueueScopeToPurge(), control, fwd.Single(), subscriptionHandler.Delete)

		schedules := admin(middleware.RequireScope(auth.ScopeSchedulesManage))
		scheduleService := app.Schedules
		if scheduleService == nil {
			scheduleService = schedulesapp.NewUnavailableService("schedule service not configured")
		}
		scheduleHandler := scheduleshttp.NewHandler(scheduleService)
		schedules.PUT("/schedules/:name", control, fwd.Single(), scheduleHandler.Upsert)
		schedules.GET("/schedules/:name", scheduleHandler.Get)
		schedules.GET("/schedules", scheduleHandler.List)
		schedules.DELETE("/schedules/:name", control, fwd.Single(), scheduleHandler.Delete)
		// A run creates a task, so it counts as a create.
		schedules.POST("/schedules/:name/run", control, middleware.RequireAvailable(scheduleService.RunAvailable), fwd.Single(), limitCreate, scheduleHandler.Run)

		queues := admin(middleware.RequireScope(auth.ScopeQueuesRead))
		queues.GET("/queues/:command/tasks", taskshttp.NewListTasksController(app.Scheduler).Handle)
		// The topic controller reads the topics that it manages, and the counters of
		// their queues.
		topicReads := admin(middleware.RequireScope(auth.ScopeQueuesRead, auth.ScopeTopicsManage))
		topicReads.GET("/topics", topicHandler.List)
		topicReads.GET("/topics/:topicName", topicHandler.Get)
		topicReads.GET("/topics/:topicName/subscriptions", subscribable, subscriptionHandler.List)
		topicReads.GET("/topics/:topicName/subscriptions/:name", subscribable, subscriptionHandler.Get)
		topicReads.GET("/queues/:command", taskshttp.NewQueueStatsController(app.Scheduler).Handle)
		// The list covers every tenant with ?allTenants=true.
		queueList := admin(middleware.OperatorForAllTenants(middleware.RequireScope(auth.ScopeQueuesRead)))
		queueList.GET("/queues", taskshttp.NewQueuesAdminController(app.Scheduler).Handle)
		// So does the trail of what administrators did.
		records := admin(middleware.OperatorForAllTenants(middleware.RequireScope(auth.ScopeQueuesRead)))
		records.GET("/audit", audithttp.NewHandler(trail).List)

		// Pause, resume and purge (ADR 0020). A pause is one record and forwards
		// like a single write; a purge is gated like the bulk requeue.
		queueControl := admin(middleware.RequireScope(auth.ScopeQueuesManage))
		queueControl.Use(middleware.RequireAvailable(app.Queues.Available))
		queueControl.POST("/queues/:command/pause", control, fwd.Single(), taskshttp.NewPauseQueueController(app.Queues).Handle)
		queueControl.POST("/queues/:command/resume", control, fwd.Single(), taskshttp.NewResumeQueueController(app.Queues).Handle)
		queueControl.POST("/queues/:command/purge", control, fwd.Batch(), taskshttp.NewPurgeQueueController(app.Queues).Handle)

		// Dead-letter administration (ADR 0009). By-ID writes forward like
		// any single-task write; the bulk requeue is gated like a batch.
		deadLetters := admin(middleware.RequireScope(auth.ScopeDLQManage))
		deadLetters.POST("/tasks/:id/requeue", control, fwd.Single(), taskshttp.NewRequeueTaskController(app.Scheduler).Handle)
		deadLetters.DELETE("/tasks/:id", control, fwd.Single(), taskshttp.NewDeleteTaskController(app.Scheduler).Handle)
		deadLetters.POST("/queues/:command/dlq/requeue", control, fwd.Batch(), taskshttp.NewRequeueDLQController(app.Scheduler).Handle)
		// Cleanup of the caller tenant's finished tasks past retention.
		deadLetters.POST("/tasks/cleanup", control, fwd.Batch(), middleware.RateLimit(app.RateLimits, ratelimit.Cleanup), taskshttp.NewCleanupExpiredController(app.Scheduler).Handle)

		// The callbacks that have not arrived (ADR 0026).
		callbacks := admin(middleware.RequireScope(auth.ScopeDLQManage))
		callbacks.Use(middleware.RequireAvailable(app.Callbacks.Available))
		callbackHandler := callbackshttp.NewHandler(app.Callbacks)
		callbacks.GET("/callbacks", callbackHandler.List)
		callbacks.POST("/callbacks/:id/redeliver", control, fwd.Single(), callbackHandler.Redeliver)

		// A copy of everything the cluster stores, of every tenant, sent by the
		// node that leads every shard. That one takes it at every cluster version: a
		// backup from before a raise is the way back from it.
		backups := admin(middleware.RequireScope(auth.ScopeOperator))
		backups.Use(middleware.EndWith(app.downloads))
		backups.POST("/cluster/backup", control, middleware.When(app.Backups.Everywhere, fwd.Stream(download.Idle)), backuphttp.NewHandler(app.Backups, download.Idle).Take)
		// The members of the cluster (ADR 0023). The leader of the first shard
		// group carries a change out, and waits for a node that is added.
		clusterHandler := clusterhttp.NewHandler(app.Members)
		available := middleware.RequireAvailable(clusterHandler.Available)
		cluster := admin(middleware.RequireScope(auth.ScopeOperator))
		cluster.Use(available)
		cluster.POST("/cluster/members", control, fwd.Longer(clusterhttp.AddTimeout), clusterHandler.Add)
		cluster.POST("/cluster/transfer", control, fwd.Longer(clusterhttp.ChangeTimeout), clusterHandler.Transfer)
		// The other two work without a leader, and on a member that waits for
		// others to go on with it: it says whom it waits for, and an operator can
		// give that one up. Members that are lost for good can be left behind below
		// the cluster version of the other routes, which cannot rise then.
		authenticated, operator := middleware.AuthMiddleware(app.ProducerValidator, app.Config), middleware.RequireScope(auth.ScopeOperator)
		stalled := unattached.Group("/admin/cluster/members", requireMember(app.CheckMember), authenticated, operator, audited)
		stalled.GET("", available, fwd.Read(), clusterHandler.Members)
		stalled.DELETE("/:"+clusterhttp.IDParam, control, clusterHandler.RemoveLost,
			requireMember(app.CheckServing), available, fwd.Longer(clusterhttp.ChangeTimeout), clusterHandler.Remove)
		// What that leader asks of one node, which can be the one it adds.
		node := unattached.Group("/admin/cluster/node", authenticated, operator, middleware.RequireAvailable(clusterHandler.Clustered))
		node.GET("", clusterHandler.View)
		node.POST("/welcome", control, clusterHandler.Welcome)
		node.POST("/groups/:"+clusterhttp.GroupParam, control, clusterHandler.Take)
		node.POST("/transferred", audited, control, clusterHandler.Transferred)
	}
	registerConsole(app)
}

// metricsHandler serves the metrics of the process together with those of one
// node; node is nil in an Application that was put together by hand.
func metricsHandler(node *prometheus.Registry) http.Handler {
	all := prometheus.Gatherers{prometheus.DefaultGatherer}
	if node != nil {
		all = append(all, node)
	}
	return promhttp.InstrumentMetricHandler(prometheus.DefaultRegisterer, promhttp.HandlerFor(all, promhttp.HandlerOpts{}))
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
