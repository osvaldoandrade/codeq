package ops

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	callbacksapp "github.com/osvaldoandrade/codeq/internal/application/callbacks"
	queuesapp "github.com/osvaldoandrade/codeq/internal/application/queues"
	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// tokenTime is when a token is looked at.
var tokenTime = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// fixed is a clock that stands still at theTime.
func fixed() time.Time { return theTime }

// configure sets what the requests depend on. It gives a batch three items at most, so that
// a short request can have too many.
func configure(cfg *config.Config) {
	cfg.Limits = config.LimitsConfig{MaxCreateBatch: 3, MaxResultBatch: 3, MaxClaimBatch: 3}
	cfg.DefaultLeaseSeconds, cfg.MaxAttemptsDefault, cfg.BackoffMaxSeconds = 60, 5, 3
	bindingClock = func() time.Time { return tokenTime }
}

// validators are what looks at the tokens of a request.
type validators struct{ producer, worker auth.Validator }

// newServer returns the HTTP API with its middleware.
func newServer(app *server.Application) http.Handler {
	app.Engine = newEngine(app.Logger)
	server.SetupMappings(app)
	return app.Engine
}

// newApplication returns the services of the server, in front of a storage that answers the
// same each time.
func newApplication(tokens validators, storage *asked) *server.Application {
	cfg := &config.Config{}
	configure(cfg)
	quiet, declared := slog.New(slog.DiscardHandler), declaredLimits(cfg)
	webhooks, err := newWebhookPolicy(cfg)
	if err != nil {
		panic(badQuestion(err.Error()))
	}
	scheduler, tasks := newScheduler(cfg, webhooks, declared, storage), askedTasks{asked: storage}
	app := &server.Application{
		Config:             cfg,
		Scheduler:          scheduler,
		Results:            askedResults{services.NewResultsService(tasks, quiet, fixed, time.UTC), storage},
		Queues:             queuesapp.NewService(askedQueues{storage}, tasks, quiet, fixed),
		Callbacks:          callbacksapp.NewService(askedCallbacks{storage}),
		Topics:             topicsapp.NewService(askedTopics{storage}, fixed),
		TopicSubscriptions: topicsapp.NewSubscriptions(askedTopics{storage}, tasks, quiet, fixed),
		Messages:           topicsapp.NewPublisher(askedMessages{storage}, webhooks, declared, fixed),
		Audit:              auditapp.NewTrail(askedTrail{storage}, fixed, quiet),
		Logger:             quiet,
		TZ:                 time.UTC,
		ProducerValidator:  tokens.producer,
		WorkerValidator:    tokens.worker,
		RateLimits:         ratelimit.NewAPI(nil, ratelimit.Bucket{}, ratelimit.Bucket{}, ratelimit.Bucket{}),
	}
	app.Schedules = schedulesapp.NewService(askedSchedules{storage}, schedulesapp.ParseCron, fixed,
		schedulesapp.WithWebhookPolicy(webhooks), schedulesapp.WithQueuePolicy(askedTopics{storage}), schedulesapp.WithTasks(scheduler), schedulesapp.WithLimits(declared))
	return app
}

func newScheduler(cfg *config.Config, webhooks *webhookpolicy.Policy, declared limits.Limits, storage *asked) askedScheduler {
	return askedScheduler{services.NewSchedulerService(askedTasks{asked: storage}, time.UTC, time.Now,
		cfg.DefaultLeaseSeconds, cfg.RequeueInspectLimit, cfg.MaxAttemptsDefault, cfg.BackoffPolicy, cfg.BackoffBaseSeconds, cfg.BackoffMaxSeconds,
		services.WithWebhookPolicy(webhooks), services.WithLimits(declared), services.WithMaxDeferralsDefault(cfg.MaxDeferralsDefault)), storage}
}

// newEngine has what the server puts in front of every route, in the same order.
func newEngine(logger *slog.Logger) *gin.Engine {
	engine := gin.New()
	engine.NoRoute(func(c *gin.Context) { apierror.Write(c, errNoRoute) })
	engine.Use(gin.CustomRecoveryWithWriter(nil, answerPanic), middleware.RequestIDMiddleware(), middleware.TraceContextMiddleware(), middleware.LoggerMiddleware(logger))
	return engine
}
