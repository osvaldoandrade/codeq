package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	backupapp "github.com/osvaldoandrade/codeq/internal/application/backup"
	callbacksapp "github.com/osvaldoandrade/codeq/internal/application/callbacks"
	queuesapp "github.com/osvaldoandrade/codeq/internal/application/queues"
	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/peerversion"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	clusterhttp "github.com/osvaldoandrade/codeq/internal/server/http/cluster"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// RaftGroupStatus is the small slice of raft state the status endpoint
// + observability surfaces need. *internal/raft.DB satisfies it.
// Defined here (not in the raft package) so the Application type avoids
// importing internal/raft transitively.
type RaftGroupStatus interface {
	IsLeader() bool
	Standing() membership.Standing
	SelfID() string
	BindAddr() string
	LeaderInfo() (id, addr string)
	LeaderHTTPAddr() string
}

type Application struct {
	Config            *config.Config
	Engine            *gin.Engine
	Scheduler         services.SchedulerService
	Results           services.ResultsService
	Queues            *queuesapp.Service
	Callbacks         *callbacksapp.Service
	Topics            *topicsapp.Service
	Schedules         *schedulesapp.Service
	Audit             *auditapp.Trail
	Backups           *backupapp.Service
	Logger            *slog.Logger
	TZ                *time.Location
	ProducerValidator auth.Validator
	WorkerValidator   auth.Validator
	RateLimits        *ratelimit.API
	// WorkerNames reports whether the header X-Worker-Id counts. Without it no
	// request can name its worker.
	WorkerNames func() bool
	// TopicSubscriptions are the receivers of a topic (ADR 0025).
	TopicSubscriptions *topicsapp.Subscriptions
	// Messages publishes to the topics (ADR 0025).
	Messages *topicsapp.Publisher
	// RaftGroups, when non-nil, is the per-shard raft state in raft
	// mode. Index = shardIdx. Empty when raft is disabled.
	RaftGroups []RaftGroupStatus
	// LeaderForward relays follower writes to the Raft leader in-process
	// (platform ADR-0022 C1.5). Nil when Raft is disabled; a nil
	// forwarder passes requests through.
	LeaderForward *leaderforward.Forwarder
	// Members changes the members of the cluster while it runs, and shows them.
	// Nil when Raft is disabled.
	Members clusterhttp.Service
	// downloads is the context of the answers that go on for as long as their client
	// reads, also of those that this node passes on from the leader.
	downloads    context.Context
	endDownloads context.CancelFunc
	// TracingShutdown closes everything but the HTTP server, at once. Drain and
	// Shutdown end with it.
	TracingShutdown func(context.Context) error
	// drain is what Drain and Shutdown do.
	drain *nodeDrain
	// Readiness decides GET /readyz and GET /healthz: the storage check, the
	// Raft check in Raft mode, and whether the node stops (Drain).
	Readiness *readiness.State
	// Metrics holds the collectors that describe this node, and not the whole
	// process: its Raft groups. GET /metrics serves them with the others.
	Metrics *prometheus.Registry
	// ClusterReport is what GET /version says about this node as a member of
	// its cluster.
	ClusterReport func() clusterversion.Report
	// CheckMember returns why this node is no full member of its cluster: it has
	// not been added, or was removed. CheckServing returns why it must not answer
	// requests about tasks, which is that, or that it waits for other members to go
	// on with it.
	CheckMember  func() error
	CheckServing func() error
	// Streams is what GET /version says about where this node takes streams.
	Streams peerversion.Streams
	// Fatal receives an error when the node can no longer run and the
	// process has to stop: it met the state of another cluster, or its build
	// cannot apply what the cluster has moved on to.
	Fatal <-chan error
	// HTTPTLS is for the listener that serves Engine. It is nil when the
	// configuration has no certificate for it, and the listener then speaks
	// plaintext.
	HTTPTLS *tls.Config
	// gatherAfter is how long the leaders of the shards stay as they are before a
	// shard moves. Zero is membership.GatherAfter. Tests set less.
	gatherAfter time.Duration
}

// EndDownloads ends the answers that go on for as long as their client reads, which
// are backups. A stop calls it first, and would otherwise wait for them until its time
// is up.
func (app *Application) EndDownloads() { app.endDownloads() }

// ApplicationOption configures the Application
type ApplicationOption func(*Application) error

// WithProducerValidator sets a custom producer validator
func WithProducerValidator(validator auth.Validator) ApplicationOption {
	return func(app *Application) error {
		app.ProducerValidator = validator
		return nil
	}
}

// WithWorkerValidator sets a custom worker validator
func WithWorkerValidator(validator auth.Validator) ApplicationOption {
	return func(app *Application) error {
		app.WorkerValidator = validator
		return nil
	}
}

// pebblePersistenceProvider is the only backend NewApplication opens.
const pebblePersistenceProvider = "pebble"

// NewApplication builds a CodeQ process that persists on Pebble.
func NewApplication(cfg *config.Config, opts ...ApplicationOption) (*Application, error) {
	if cfg.PersistenceProvider != "" && cfg.PersistenceProvider != pebblePersistenceProvider {
		return nil, fmt.Errorf("persistence provider %q is not supported; CodeQ persists on pebble", cfg.PersistenceProvider)
	}
	return newPebbleApplication(cfg, opts...)
}
