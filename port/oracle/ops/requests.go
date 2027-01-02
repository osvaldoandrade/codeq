package ops

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	audithttp "github.com/osvaldoandrade/codeq/internal/server/http/audit"
	callbackshttp "github.com/osvaldoandrade/codeq/internal/server/http/callbacks"
	scheduleshttp "github.com/osvaldoandrade/codeq/internal/server/http/schedules"
	taskshttp "github.com/osvaldoandrade/codeq/internal/server/http/tasks"
	topicshttp "github.com/osvaldoandrade/codeq/internal/server/http/topics"
	whoamihttp "github.com/osvaldoandrade/codeq/internal/server/http/whoami"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var requestOps = []Op{
	{
		Name: "http.request", In: "method path claims body", Out: "status body calls",
		From: "the handlers of internal/server/http, in front of a service that writes down what it is asked for; claims are those of the token, which middleware has checked; the limits are a body of 1 MiB and 3 items of a batch",
		Do:   answerRequest,
	},
	{
		Name: "error.table", In: "", Out: "table", From: "pkg/domain.ErrorCodes and the messages declared with them, internal/server/apierror.Status, internal/server/apierror.StatusDecidedFromTheStore, pkg/domain.RetryAfter",
		Do: func(Args) Answer { return ok(encoded(errorTable())) },
	},
	{
		Name: "error.answer", In: "code message retry_after_ns token", Out: "status body retry_after challenge", From: "internal/server/apierror.Write, for a request with that header Authorization",
		Do: func(in Args) Answer {
			err := &domain.Error{Code: in.Text(0), Message: in.Text(1), RetryAfter: time.Duration(in.Int64(2))}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			c.Request.Header.Set("Authorization", in.Text(3))
			apierror.Write(c, err)
			return ok(recorder.Code, recorder.Body.Bytes(), recorder.Header().Get("Retry-After"), recorder.Header().Get("WWW-Authenticate"))
		},
	},
}

// errorRow is what a client can rely on for an error code.
type errorRow struct {
	Code             string `json:"code"`
	Status           int    `json:"status"`
	Message          string `json:"message"`
	RetryAfter       int64  `json:"retryAfterSeconds,omitempty"`
	DecidedFromStore bool   `json:"decidedFromTheStore"`
}

func errorTable() []errorRow {
	rows := make([]errorRow, 0, len(perCode))
	for _, declared := range perCode {
		status := apierror.Status(declared.Code)
		wait, _ := domain.RetryAfter(declared)
		rows = append(rows, errorRow{declared.Code, status, declared.Message, int64(wait.Seconds()), apierror.StatusDecidedFromTheStore(status)})
	}
	return rows
}

// tokenTime is when a token is looked at.
var tokenTime = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

func answerRequest(in Args) Answer {
	claims := in.claims(2)
	tenant, err := authclaims.ResolveTenantID(claims)
	if err != nil {
		panic(badQuestion(err.Error()))
	}
	var scope *authclaims.BindingScope
	if authclaims.RequiresBindingScope(claims) {
		if scope, err = authclaims.ResolveBindingScope(claims, tokenTime); err != nil {
			panic(badQuestion(err.Error()))
		}
	}
	service := &asked{calls: []call{}}
	request, err := http.NewRequest(in.Text(0), in.Text(1), bytes.NewReader(in.Bytes(3))) //nolint:noctx // nobody cancels it.
	if err != nil {
		panic(badQuestion(err.Error()))
	}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("tenantID", tenant)
		c.Set("userClaims", claims)
		c.Set("workerClaims", claims)
		c.Set("bindingScope", scope)
		if authclaims.IsAdmin(claims) {
			c.Set("userRole", authclaims.AdminRole)
		}
	})
	routes(engine, service)
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	answered := recorder.Body.String()
	if service.now != "" {
		answered = strings.ReplaceAll(answered, service.now, "now")
	}
	return ok(recorder.Code, answered, encoded(service.calls))
}

// declared are limits that a request can pass.
var declared = limits.Limits{MaxBodyBytes: 1 << 20, MaxCreateBatch: 3, MaxResultBatch: 3, MaxClaimBatch: 3}

// routes are those of the server that read something from a request.
func routes(engine *gin.Engine, service *asked) {
	api := engine.Group("/v1/codeq")
	api.POST("/tasks", taskshttp.NewCreateTaskController(service).Handle)
	api.POST("/tasks/batch", taskshttp.NewBatchCreateTaskController(service, declared).Handle)
	api.POST("/topics/:topicName/publish", taskshttp.NewPublishController(service).Handle)
	api.POST("/tasks/:id/cancel", taskshttp.NewCancelTaskController(service).Handle)
	api.POST("/tasks/claim", taskshttp.NewClaimTaskController(service).Handle)
	api.POST("/tasks/claim/batch", taskshttp.NewBatchClaimTaskController(service, declared).Handle)
	api.POST("/tasks/:id/heartbeat", taskshttp.NewHeartbeatController(service).Handle)
	api.POST("/tasks/:id/progress", taskshttp.NewProgressController(service).Handle)
	api.POST("/tasks/:id/abandon", taskshttp.NewAbandonController(service).Handle)
	api.POST("/tasks/:id/nack", taskshttp.NewNackController(service).Handle)
	api.POST("/tasks/:id/defer", taskshttp.NewDeferController(service).Handle)
	api.POST("/tasks/:id/result", taskshttp.NewSubmitResultController(service).Handle)
	api.POST("/tasks/batch/results", taskshttp.NewBatchSubmitResultController(service, declared).Handle)
	api.GET("/tasks/:id", taskshttp.NewGetTaskController(service).Handle)
	api.GET("/tasks/:id/result", taskshttp.NewGetResultController(service).Handle)
	api.GET("/whoami", whoamihttp.Handle)
	administration(api.Group("/admin"), service)
}

func administration(admin *gin.RouterGroup, service *asked) {
	admin.GET("/queues", taskshttp.NewQueuesAdminController(service).Handle)
	admin.GET("/queues/:command", taskshttp.NewQueueStatsController(service).Handle)
	admin.GET("/queues/:command/tasks", taskshttp.NewListTasksController(service).Handle)
	admin.POST("/queues/:command/pause", taskshttp.NewPauseQueueController(service).Handle)
	admin.POST("/queues/:command/resume", taskshttp.NewResumeQueueController(service).Handle)
	admin.POST("/queues/:command/purge", taskshttp.NewPurgeQueueController(service).Handle)
	admin.POST("/queues/:command/dlq/requeue", taskshttp.NewRequeueDLQController(service).Handle)
	admin.POST("/tasks/:id/requeue", taskshttp.NewRequeueTaskController(service).Handle)
	admin.DELETE("/tasks/:id", taskshttp.NewDeleteTaskController(service).Handle)
	admin.POST("/tasks/cleanup", taskshttp.NewCleanupExpiredController(service).Handle)
	schedules := scheduleshttp.NewHandler(askedSchedules{service})
	admin.PUT("/schedules/:name", schedules.Upsert)
	admin.GET("/schedules/:name", schedules.Get)
	admin.GET("/schedules", schedules.List)
	admin.DELETE("/schedules/:name", schedules.Delete)
	admin.POST("/schedules/:name/run", schedules.Run)
	topics := topicshttp.NewHandler(askedTopics{service})
	admin.PUT("/topics/:topicName", topics.Upsert)
	admin.GET("/topics/:topicName", topics.Get)
	admin.GET("/topics", topics.List)
	admin.DELETE("/topics/:topicName", topics.Delete)
	subscriptions := topicshttp.NewSubscriptionHandler(askedSubscriptions{service})
	admin.PUT("/topics/:topicName/subscriptions/:name", subscriptions.Upsert)
	admin.GET("/topics/:topicName/subscriptions", subscriptions.List)
	admin.DELETE("/topics/:topicName/subscriptions/:name", subscriptions.Delete)
	callbacks := callbackshttp.NewHandler(askedCallbacks{service})
	admin.GET("/callbacks", callbacks.List)
	admin.POST("/callbacks/:id/redeliver", callbacks.Redeliver)
	admin.GET("/audit", audithttp.NewHandler(askedTrail{service}).List)
}

// Quiet keeps the code of the server from writing into the standard output, where the
// answers go, and from logging what it refuses. It also makes UTC the zone of the
// process, so that the answers are the same on every machine.
func Quiet() {
	time.Local = time.UTC
	gin.SetMode(gin.ReleaseMode)
	slog.SetDefault(slog.New(slog.DiscardHandler))
}
