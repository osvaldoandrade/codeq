package ops

import (
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	callbacksapp "github.com/osvaldoandrade/codeq/internal/application/callbacks"
	queuesapp "github.com/osvaldoandrade/codeq/internal/application/queues"
	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// tokenTime is when a token is looked at.
var tokenTime = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// configure sets what the requests depend on. It gives a batch three items at most, so that
// a short request can have too many.
func configure(cfg *config.Config) {
	cfg.Limits = config.LimitsConfig{MaxCreateBatch: 3, MaxResultBatch: 3, MaxClaimBatch: 3}
	cfg.DefaultLeaseSeconds, cfg.RequeueInspectLimit, cfg.MaxAttemptsDefault, cfg.MaxDeferralsDefault = 60, 50, 5, 1000
	cfg.BackoffPolicy, cfg.BackoffBaseSeconds, cfg.BackoffMaxSeconds = "fixed", 1, 3
	cfg.AbsoluteIdentityBudget = 1000
	setBindingClock()
}

var setBindingClock = sync.OnceFunc(func() { bindingClock = func() time.Time { return tokenTime } })

func newConfig() *config.Config {
	cfg := &config.Config{}
	configure(cfg)
	return cfg
}

// validators are what looks at the tokens of a request.
type validators struct{ producer, worker auth.Validator }

// newServer returns the HTTP API with its middleware.
func newServer(app *server.Application) http.Handler {
	app.Engine = newEngine(app.Logger)
	server.SetupMappings(app)
	return app.Engine
}

// bareApplication is a server without a store, whose trail is this one.
func bareApplication(cfg *config.Config, tokens validators, trail auditapp.Store, now func() time.Time) *server.Application {
	quiet := slog.New(slog.DiscardHandler)
	return &server.Application{
		Config:            cfg,
		Audit:             auditapp.NewTrail(trail, now, quiet),
		Logger:            quiet,
		TZ:                time.UTC,
		ProducerValidator: tokens.producer,
		WorkerValidator:   tokens.worker,
		RateLimits:        ratelimit.NewAPI(nil, ratelimit.Bucket{}, ratelimit.Bucket{}, ratelimit.Bucket{}),
	}
}

// newApplication returns the services of the server over its store, put together as
// internal/bootstrap/server does. TestARealServerAnswersTheSame finds what is not the same.
func newApplication(cfg *config.Config, tokens validators, s *storage) *server.Application {
	app := bareApplication(cfg, tokens, askedAudit{pebblestore.NewAuditStore(s.db), s.asked}, s.clock)
	declared, tasks, topics := declaredLimits(cfg), askedTasks{s.tasks, s.asked}, askedTopics{s.topics, s.asked}
	webhooks, err := newWebhookPolicy(cfg)
	check(err)
	scheduler := func(opts ...services.SchedulerOption) askedScheduler {
		return askedScheduler{services.NewSchedulerService(tasks, time.UTC, s.clock, cfg.DefaultLeaseSeconds, cfg.RequeueInspectLimit, cfg.MaxAttemptsDefault, cfg.BackoffPolicy, cfg.BackoffBaseSeconds, cfg.BackoffMaxSeconds, opts...), s.asked}
	}
	app.Scheduler = scheduler(services.WithWebhookPolicy(webhooks), services.WithLimits(declared), services.WithMaxDeferralsDefault(cfg.MaxDeferralsDefault))
	app.Results = askedResults{services.NewResultsService(s.results, app.Logger, s.clock, time.UTC), s.asked}
	app.Queues = queuesapp.NewService(askedQueues{s.queues, s.asked}, tasks, app.Logger, s.clock)
	app.Callbacks = callbacksapp.NewService(askedCallbacks{pebblestore.Outboxes{s.outbox}, s.asked})
	app.Topics = topicsapp.NewService(topics, s.clock)
	app.TopicSubscriptions = topicsapp.NewSubscriptions(topics, tasks, app.Logger, s.clock)
	app.Messages = topicsapp.NewPublisher(askedMessages{pebblestore.NewPublisher(s.topics, s.tasks), s.asked}, webhooks, declared, s.clock)
	schedules := pebblestore.NewScheduleStore(s.db)
	schedules.SetLimits(declared)
	app.Schedules = schedulesapp.NewService(askedSchedules{schedules, s.asked}, schedulesapp.ParseCron, s.clock,
		schedulesapp.WithWebhookPolicy(webhooks), schedulesapp.WithQueuePolicy(s.db), schedulesapp.WithTasks(scheduler()), schedulesapp.WithLimits(declared))
	return app
}

// newEngine has what the server puts in front of every route, in the same order.
func newEngine(logger *slog.Logger) *gin.Engine {
	engine := gin.New()
	engine.NoRoute(func(c *gin.Context) { apierror.Write(c, errNoRoute) })
	engine.Use(gin.CustomRecoveryWithWriter(nil, answerPanic), middleware.RequestIDMiddleware(), middleware.TraceContextMiddleware(), middleware.LoggerMiddleware(logger))
	return engine
}
