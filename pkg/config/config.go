package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultIdentityServiceURL is the identity service of a configuration that
// names none.
const DefaultIdentityServiceURL = "http://api.codecompany.ai"

// Config is the server configuration: the YAML file, overlaid by environment
// variables, with defaults filled in. Validate reports every problem at once.
//
// A field is a setting of the file under the key in its yaml tag, and the
// loader refuses a key that no field has. The three json.RawMessage fields
// have a tag of their own in the type file: the key is the name of the field
// with a lower-case first letter, and its value a mapping or a string that
// holds JSON.
type Config struct {
	TopicControllerAuthorityURL string          `yaml:"topicControllerAuthorityUrl"`
	Port                        int             `yaml:"port"`
	PersistenceProvider         string          `yaml:"persistenceProvider"`
	PersistenceConfig           json.RawMessage `yaml:"-"`
	TracingEnabled              bool            `yaml:"tracingEnabled"`
	TracingServiceName          string          `yaml:"tracingServiceName"`
	TracingOtlpEndpoint         string          `yaml:"tracingOtlpEndpoint"`
	TracingOtlpInsecure         bool            `yaml:"tracingOtlpInsecure"`
	TracingSampleRatio          float64         `yaml:"tracingSampleRatio"`
	IdentityServiceURL          string          `yaml:"identityServiceUrl"`
	IdentityServiceApiKey       string          `yaml:"identityServiceApiKey"`
	IdentityJwksURL             string          `yaml:"identityJwksUrl"`
	IdentityIssuer              string          `yaml:"identityIssuer"`
	IdentityAudience            string          `yaml:"identityAudience"`
	ProducerAuthProvider        string          `yaml:"producerAuthProvider"`
	ProducerAuthConfig          json.RawMessage `yaml:"-"`
	Timezone                    string          `yaml:"timezone"`
	LogLevel                    string          `yaml:"logLevel"`
	LogFormat                   string          `yaml:"logFormat"`
	// AccessLog writes a line for every HTTP request, whatever LogLevel says. It
	// has no token and no payload in it (docs/observability.md). Env ACCESS_LOG.
	AccessLog bool   `yaml:"accessLog"`
	Env       string `yaml:"env"`
	// DevAllowRoleHeader lets a request whose token carries no role take its
	// role from the X-Role request header, so a local setup can reach the
	// administrative routes without an administrator token. It widens
	// access, so it is off unless set, whatever Env is; never enable it
	// outside development. The server logs a warning at startup while it is
	// on. Env DEV_ALLOW_ROLE_HEADER.
	DevAllowRoleHeader              bool            `yaml:"devAllowRoleHeader"`
	DefaultLeaseSeconds             int             `yaml:"defaultLeaseSeconds"`
	RequeueInspectLimit             int             `yaml:"requeueInspectLimit"`
	LocalArtifactsDir               string          `yaml:"localArtifactsDir"`
	MaxAttemptsDefault              int             `yaml:"maxAttemptsDefault"`
	MaxDeferralsDefault             int             `yaml:"maxDeferralsDefault"`
	AbsoluteIdentityBudget          int             `yaml:"absoluteExpiryMaxIdentitiesPerShard"`
	BackoffPolicy                   string          `yaml:"backoffPolicy"`
	BackoffBaseSeconds              int             `yaml:"backoffBaseSeconds"`
	BackoffMaxSeconds               int             `yaml:"backoffMaxSeconds"`
	WorkerJwksURL                   string          `yaml:"workerJwksUrl"`
	WorkerAudience                  string          `yaml:"workerAudience"`
	WorkerIssuer                    string          `yaml:"workerIssuer"`
	WorkerAuthProvider              string          `yaml:"workerAuthProvider"`
	WorkerAuthConfig                json.RawMessage `yaml:"-"`
	AllowedClockSkewSeconds         int             `yaml:"allowedClockSkewSeconds"`
	WebhookHmacSecret               string          `yaml:"webhookHmacSecret"`
	ResultWebhookMaxAttempts        int             `yaml:"resultWebhookMaxAttempts"`
	ResultWebhookBaseBackoffSeconds int             `yaml:"resultWebhookBaseBackoffSeconds"`
	ResultWebhookMaxBackoffSeconds  int             `yaml:"resultWebhookMaxBackoffSeconds"`
	ResultWebhookWindowSeconds      int             `yaml:"resultWebhookWindowSeconds"`
	RateLimit                       RateLimitConfig `yaml:"rateLimit"`
	Raft                            RaftConfig      `yaml:"raft"`
	TLS                             TLSConfig       `yaml:"tls"`
	Webhooks                        WebhooksConfig  `yaml:"webhooks"`
	Limits                          LimitsConfig    `yaml:"limits"`
	Audit                           AuditConfig     `yaml:"audit"`
	Shutdown                        ShutdownConfig  `yaml:"shutdown"`
	Metrics                         MetricsConfig   `yaml:"metrics"`
	Storage                         StorageConfig   `yaml:"storage"`
	Memory                          MemoryConfig    `yaml:"memory"`
	Console                         ConsoleConfig   `yaml:"console"`
	// WorkerStreamAddr enables the bidirectional worker gRPC stream when
	// non-empty (e.g. ":9091"). Use this to escape the HTTP middleware
	// tax on the claim+result hot path — one stream per worker carries
	// every Ready/Result/Heartbeat instead of a fresh HTTP req per call.
	// Empty value keeps the old REST-only behavior.
	WorkerStreamAddr string `yaml:"workerStreamAddr"`

	// ProducerStreamAddr enables the bidirectional producer gRPC stream
	// when non-empty (e.g. ":9092"). Same goal as WorkerStreamAddr but
	// for POST /tasks — one stream per producer pipelines CreateTask
	// events, server acks asynchronously by seq. Phase 3 of the
	// throughput refactor.
	ProducerStreamAddr string `yaml:"producerStreamAddr"`

	// WorkerStreamAdvertiseAddr and ProducerStreamAdvertiseAddr are the
	// addresses, host:port, at which clients reach the streams of this node when
	// something stands in between, such as a proxy. While this node leads a Raft
	// cluster the other ones send the clients of their own streams there. Without
	// them they name the host at which they reach this node over HTTP, and the port
	// it listens on.
	WorkerStreamAdvertiseAddr   string `yaml:"workerStreamAdvertiseAddr"`
	ProducerStreamAdvertiseAddr string `yaml:"producerStreamAdvertiseAddr"`

	// superfluous are the settings to delete that only the loader can see: the
	// removed ones that it found and ignored, and the deprecated ones that go
	// away whatever their value. Deprecations returns them.
	superfluous []Deprecation `yaml:"-"`
}

// RaftConfig enables in-process raft replication on top of the embedded
// Pebble store. When Enabled is true, every Set/Delete/CommitBatch on the
// pebble repository layer flows through a raft.Apply and lands on every
// replica's Pebble via the FSM. Reads stay local (and may be stale on
// followers).
//
// SelfID must appear in Peers. BindAddr is the listen address for the
// raft TCP transport (separate from the gRPC / HTTP listeners). Raft
// announces it to the peers, so a wildcard such as ":7000" works only with
// MuxEnabled, which announces the entry of the node in Peers instead.
// Bootstrap must be true on exactly ONE node during initial cluster
// formation; subsequent restarts ignore it because raft already has
// state on disk. The node forms the cluster once every other node in
// PeerHTTPAddrs has answered that it holds nothing of one either. Peers is
// read then and never again: the members change through the administrative
// routes (docs/cluster-operations.md), and a node that is added that way
// sets Join instead of Bootstrap.
//
// With persistenceConfig.numShards > 1 every Pebble shard runs its own raft
// group.
type RaftConfig struct {
	Enabled   bool              `yaml:"enabled"`
	SelfID    string            `yaml:"selfId"`
	BindAddr  string            `yaml:"bindAddr"` // e.g. "10.0.0.1:7000"
	Bootstrap bool              `yaml:"bootstrap"`
	Peers     map[string]string `yaml:"peers"` // id → bindAddr (including self)
	// Join lists HTTP base URLs of members of a running cluster this node is
	// to be added to. At the start the node asks them whether its release can
	// run there. Then it serves nothing until an operator adds it with
	// `codeq cluster add`. It excludes Bootstrap, and a node that is a member
	// already does not need it. Neither does one that was a member and has lost
	// its data: it hears so from the nodes in PeerHTTPAddrs. The node needs an
	// address of its own that the members can reach: its entry in Peers, or
	// BindAddr. Env RAFT_JOIN, "url,url,...".
	Join []string `yaml:"join"`
	// MuxEnabled puts every Pebble shard's raft group on a single TCP
	// listener at BindAddr, demuxed by a uint32 group ID prefix. With
	// MuxEnabled=false (default), each shard gets its own TCP port
	// (BindAddr + shardIdx) — the M1/M2 behavior. Opt-in for new
	// deployments; cluster topology changes so it's NOT a rolling
	// upgrade for live clusters.
	MuxEnabled bool `yaml:"muxEnabled"`
	// PeerHTTPAddrs maps each raft peer ID to its HTTP base URL (e.g.
	// "http://node-1:8080"). Surfaced in /v1/codeq/raft/status so ops
	// tooling and smart clients can route writes directly at the
	// leader's HTTP listener. A node with an empty data directory asks the
	// others here whether there was a cluster before; without their addresses
	// it takes itself for a new one. Optional; status reports an empty URL
	// when a peer's HTTP addr isn't configured. A member that is not named
	// here is known by the record that adding a node to the cluster writes;
	// an entry here counts for more than the record.
	PeerHTTPAddrs map[string]string `yaml:"peerHTTPAddrs"`
	// PeerHTTPCAFile holds the certificates, in PEM, of the CAs that sign the
	// certificates of the https:// URLs in PeerHTTPAddrs. Unset trusts the
	// CAs of the system. Env RAFT_PEER_HTTP_CA_FILE.
	PeerHTTPCAFile string `yaml:"peerHTTPCAFile"`
	// AllowInsecure states that Raft is meant to listen in plaintext on an
	// address other hosts can reach, because something else protects the
	// port. Without it the server refuses to start like that (Validate). An
	// address on loopback does not need it, and neither does a cluster with
	// tls.raft.mode. Env RAFT_ALLOW_INSECURE.
	AllowInsecure bool `yaml:"allowInsecure"`
	// KeepLeadersTogether has the node that leads the first shard lead the
	// others too: a node that leads one of them hands it over some seconds
	// after an election. A claim only finds the tasks of the shards that its
	// node leads. Unset is true, and nil after a load says that nobody has
	// set it. Env RAFT_KEEP_LEADERS_TOGETHER.
	KeepLeadersTogether *bool `yaml:"keepLeadersTogether"`
	// PeerDialAddrs maps every other peer ID to the address this node dials
	// to reach that peer's Raft listener, in place of the peer's address
	// in Peers. It changes only where this node connects: Peers stays the
	// replicated configuration and the address each voter advertises.
	// Empty (the default) dials the Peers addresses. When set it must name
	// every peer except SelfID. It exists so a fault-injection harness can
	// put a proxy on each link between two voters (docs/resilience.md).
	// Env RAFT_PEER_DIAL_ADDRS, "id=host:port,...".
	PeerDialAddrs       map[string]string `yaml:"peerDialAddrs"`
	HeartbeatMS         int               `yaml:"heartbeatMS"`
	ElectionMS          int               `yaml:"electionMS"`
	LeaderLeaseMS       int               `yaml:"leaderLeaseMS"`
	CommitMS            int               `yaml:"commitMS"`
	ApplyTimeoutSeconds int               `yaml:"applyTimeoutSeconds"`
	// MaxClusterVersion holds the cluster version back (docs/upgrading.md).
	// Unset, the leader raises the version once every node runs a build that
	// supports the next one, and from then on no node can go back to the
	// previous release. While any node sets it, the version does not rise
	// above it; 0 is a pin like any other. It never lowers a version, and it
	// also holds back a node without Raft. Env RAFT_MAX_CLUSTER_VERSION.
	MaxClusterVersion *int `yaml:"maxClusterVersion"`
	// TopicCatalogProtocol "v1" enables the replicated topic catalog
	// whatever the cluster version is. It is a deprecated setting, see
	// Deprecations.
	TopicCatalogProtocol string `yaml:"topicCatalogProtocol"`
	// ScheduleCatalogProtocol "v1" enables replicated recurring schedules
	// whatever the cluster version is. It is a deprecated setting, see
	// Deprecations.
	ScheduleCatalogProtocol string `yaml:"scheduleCatalogProtocol"`
	// SnapshotRetain is how many FSM snapshots each voter keeps on disk.
	// 0 (default) is auto: 1 on data volumes of at most 1 GiB, else 2.
	// Env RAFT_SNAPSHOT_RETAIN.
	SnapshotRetain int `yaml:"snapshotRetain"`
	// TrailingLogs is how many applied entries survive log compaction
	// after a snapshot (default 2048). Env RAFT_TRAILING_LOGS.
	TrailingLogs int `yaml:"trailingLogs"`
}

// LoadConfig reads the YAML file at filePath, overlays the environment on it
// and fills in the defaults. A file that cannot be read is an error; see
// LoadConfigOptional.
//
// Nothing the configuration says is dropped without a word. A key that is
// not a setting, a value of the wrong type, a variable that cannot be read
// and a setting that a release removed all fail the load, and the error
// joins every one of them, one per line: UnknownKeyError, FileError,
// EnvError and RemovedKeyError. A removed setting that the server can ignore,
// because it asks for what the server does anyway, is one of Deprecations.
func LoadConfig(filePath string) (*Config, error) {
	return loaded(overlay(readFile(filePath)))
}

// LoadConfigOptional is LoadConfig for a configuration that may have no file:
// with an empty filePath it is the environment and the defaults. A filePath
// that names a file has to be readable, because a server that ignored a
// missing one would run with settings nobody chose.
func LoadConfigOptional(filePath string) (*Config, error) {
	return loaded(load(filePath))
}

func loaded(c *Config, errs []error) (*Config, error) {
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// Check is LoadConfigOptional and Validate in one pass: err joins what is
// wrong with the file, with the environment and with the values, so an
// operator sees all of it at once. The Config is returned with an error too,
// holding what could be read, for a caller that has more to check; it is fit
// to serve only when err is nil. It is nil when the file cannot be read or is
// not YAML.
func Check(filePath string) (*Config, error) {
	c, errs := load(filePath)
	if c != nil {
		errs = append(errs, c.problems()...)
	}
	return c, errors.Join(errs...)
}

func load(filePath string) (*Config, []error) {
	if strings.TrimSpace(filePath) == "" {
		return overlay(&file{}, nil)
	}
	return overlay(readFile(filePath))
}

// overlay applies the environment and the defaults to f, the settings of the
// file, and adds what is wrong with the environment to errs. The environment
// is checked even when f is nil, because the file is missing, say: its
// mistakes are its own.
//
// Order matters: a variable must land before the default that would otherwise
// replace an empty value.
func overlay(f *file, errs []error) (*Config, []error) {
	usable := f != nil
	if !usable {
		f = &file{}
	}
	c := f.config()
	errs = append(errs, c.dropProducerAsWorker(f.AllowProducerAsWorker)...)
	errs = append(errs, removedVariables()...)
	errs = append(errs, applyEnvironment(c, os.Getenv)...)
	if !usable {
		return nil, errs
	}
	applyDefaults(c)
	applyStorageDefaults(c)
	applyWebhooksDefaults(c)
	applyLimitsDefaults(c)
	applyAuditDefaults(c)
	applyShutdownDefaults(c)
	applyMetricsDefaults(c)
	applyAuthDefaults(c)
	return c, errs
}

// providerJWKS is the auth provider of a role that names none and has the
// URL of a key set.
const providerJWKS = "jwks"

// applyAuthDefaults selects the jwks provider for a role that has the URL of
// a key set and names no provider, which is how one was written before there
// were others. The settings of the role are the provider's configuration
// unless it has a block of its own.
func applyAuthDefaults(c *Config) {
	if c.ProducerAuthProvider == "" && c.IdentityJwksURL != "" {
		c.ProducerAuthProvider = providerJWKS
	}
	if c.ProducerAuthProvider == providerJWKS && c.ProducerAuthConfig == nil {
		c.ProducerAuthConfig = c.producerKeySet()
	}
	if c.WorkerAuthProvider == "" && c.WorkerJwksURL != "" {
		c.WorkerAuthProvider = providerJWKS
	}
	if c.WorkerAuthProvider == providerJWKS && c.WorkerAuthConfig == nil {
		c.WorkerAuthConfig = c.workerKeySet()
	}
}

// producerKeySet is the configuration of the jwks provider that the identity
// settings stand for.
func (c *Config) producerKeySet() json.RawMessage {
	return c.keySet(c.IdentityJwksURL, c.IdentityIssuer, c.IdentityAudience)
}

// workerKeySet is the configuration of the jwks provider that the worker
// settings stand for.
func (c *Config) workerKeySet() json.RawMessage {
	return c.keySet(c.WorkerJwksURL, c.WorkerIssuer, c.WorkerAudience)
}

func (c *Config) keySet(jwksURL, issuer, audience string) json.RawMessage {
	block, _ := json.Marshal(map[string]any{
		"jwksUrl":     jwksURL,
		"issuer":      issuer,
		"audience":    audience,
		"clockSkew":   time.Duration(c.AllowedClockSkewSeconds) * time.Second,
		"httpTimeout": 5 * time.Second,
	})
	return block
}

// applyEnvironment overlays every variable the server reads on c and returns
// what is wrong with them. The functions it calls hold one line per variable.
func applyEnvironment(c *Config, get func(string) string) []error {
	env := &environment{get: get}
	applyServerEnv(env, c)
	applyTLSEnv(env, c)
	applyRaftEnv(env, c)
	applyTracingEnv(env, c)
	applyIdentityEnv(env, c)
	applyTaskPolicyEnv(env, c)
	applyStorageEnv(env, c)
	applyWebhooksEnv(env, c)
	applyLimitsEnv(env, c)
	applyMetricsEnv(env, c)
	applyRateLimitEnv(env, c)
	applyAuditEnv(env, c)
	applyShutdownEnv(env, c)
	applyConsoleEnv(env, c)
	return env.errs
}

// applyServerEnv reads the listener, environment, logging and persistence
// overrides. The variable is CODEQ_ENV because ENV belongs to the shell.
func applyServerEnv(env *environment, c *Config) {
	env.integer(&c.Port, "PORT")
	env.text(&c.Env, "CODEQ_ENV")
	env.text(&c.LogLevel, "LOG_LEVEL")
	env.text(&c.LogFormat, "LOG_FORMAT")
	env.boolean(&c.AccessLog, "ACCESS_LOG")
	env.text(&c.PersistenceProvider, "PERSISTENCE_PROVIDER")
	env.block(&c.PersistenceConfig, "PERSISTENCE_CONFIG")
	env.boolean(&c.DevAllowRoleHeader, "DEV_ALLOW_ROLE_HEADER")
	env.text(&c.WorkerStreamAddr, "WORKER_STREAM_ADDR")
	env.text(&c.ProducerStreamAddr, "PRODUCER_STREAM_ADDR")
	env.text(&c.WorkerStreamAdvertiseAddr, "WORKER_STREAM_ADVERTISE_ADDR")
	env.text(&c.ProducerStreamAdvertiseAddr, "PRODUCER_STREAM_ADVERTISE_ADDR")
}

// LeadersTogether resolves KeepLeadersTogether: true while it is not set.
func (r RaftConfig) LeadersTogether() bool {
	return r.KeepLeadersTogether == nil || *r.KeepLeadersTogether
}

// applyRaftEnv reads the Raft overrides. RAFT_PEERS, RAFT_PEER_HTTP_ADDRS and
// RAFT_PEER_DIAL_ADDRS are "id=addr,id=addr,...".
func applyRaftEnv(env *environment, c *Config) {
	env.boolean(&c.Raft.Enabled, "RAFT_ENABLED")
	env.text(&c.Raft.SelfID, "RAFT_SELF_ID")
	env.text(&c.Raft.BindAddr, "RAFT_BIND_ADDR")
	env.boolean(&c.Raft.Bootstrap, "RAFT_BOOTSTRAP")
	env.pairs(&c.Raft.Peers, "RAFT_PEERS")
	env.list(&c.Raft.Join, "RAFT_JOIN")
	env.pairs(&c.Raft.PeerHTTPAddrs, "RAFT_PEER_HTTP_ADDRS")
	env.text(&c.Raft.PeerHTTPCAFile, "RAFT_PEER_HTTP_CA_FILE")
	env.boolean(&c.Raft.AllowInsecure, "RAFT_ALLOW_INSECURE")
	env.optionalBoolean(&c.Raft.KeepLeadersTogether, "RAFT_KEEP_LEADERS_TOGETHER")
	env.pairs(&c.Raft.PeerDialAddrs, "RAFT_PEER_DIAL_ADDRS")
	env.positive(&c.Raft.HeartbeatMS, "RAFT_HEARTBEAT_MS")
	env.positive(&c.Raft.ElectionMS, "RAFT_ELECTION_MS")
	env.positive(&c.Raft.LeaderLeaseMS, "RAFT_LEADER_LEASE_MS")
	env.positive(&c.Raft.CommitMS, "RAFT_COMMIT_MS")
	env.positive(&c.Raft.ApplyTimeoutSeconds, "RAFT_APPLY_TIMEOUT_SECONDS")
	env.boolean(&c.Raft.MuxEnabled, "RAFT_MUX_ENABLED")
	env.optionalInteger(&c.Raft.MaxClusterVersion, "RAFT_MAX_CLUSTER_VERSION")
	env.text(&c.Raft.TopicCatalogProtocol, envTopicCatalogProtocol)
	env.text(&c.Raft.ScheduleCatalogProtocol, envScheduleCatalogProtocol)
	env.integer(&c.Raft.SnapshotRetain, "RAFT_SNAPSHOT_RETAIN")
	env.integer(&c.Raft.TrailingLogs, "RAFT_TRAILING_LOGS")
}

// applyTracingEnv reads the tracing overrides; the CODEQ-specific variable wins over the generic OTEL_ one.
func applyTracingEnv(env *environment, c *Config) {
	env.boolean(&c.TracingEnabled, "TRACING_ENABLED")
	env.text(&c.TracingServiceName, "TRACING_SERVICE_NAME", "OTEL_SERVICE_NAME")
	env.text(&c.TracingOtlpEndpoint, "TRACING_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT")
	env.boolean(&c.TracingOtlpInsecure, "TRACING_OTLP_INSECURE", "OTEL_EXPORTER_OTLP_INSECURE")
	env.number(&c.TracingSampleRatio, "TRACING_SAMPLE_RATIO")
}

// applyIdentityEnv reads the identity, auth provider and artifact overrides.
func applyIdentityEnv(env *environment, c *Config) {
	env.text(&c.IdentityServiceURL, "IDENTITY_SERVICE_URL")
	env.text(&c.IdentityServiceApiKey, "IDENTITY_SERVICE_API_KEY")
	env.text(&c.IdentityJwksURL, "IDENTITY_JWKS_URL")
	env.text(&c.IdentityIssuer, "IDENTITY_ISSUER")
	env.text(&c.IdentityAudience, "IDENTITY_AUDIENCE")
	env.text(&c.TopicControllerAuthorityURL, "TOPIC_CONTROLLER_AUTHORITY_URL")
	env.text(&c.ProducerAuthProvider, "PRODUCER_AUTH_PROVIDER")
	env.block(&c.ProducerAuthConfig, "PRODUCER_AUTH_CONFIG")
	env.text(&c.WorkerAuthProvider, "WORKER_AUTH_PROVIDER")
	env.block(&c.WorkerAuthConfig, "WORKER_AUTH_CONFIG")
	env.text(&c.LocalArtifactsDir, "LOCAL_ARTIFACTS_DIR")
}

// applyTaskPolicyEnv reads the retry, lease and webhook overrides.
func applyTaskPolicyEnv(env *environment, c *Config) {
	env.integer(&c.DefaultLeaseSeconds, "DEFAULT_LEASE_SECONDS")
	env.integer(&c.RequeueInspectLimit, "REQUEUE_INSPECT_LIMIT")
	env.integer(&c.MaxAttemptsDefault, "MAX_ATTEMPTS_DEFAULT")
	env.integer(&c.MaxDeferralsDefault, "MAX_DEFERRALS_DEFAULT")
	env.integer(&c.AbsoluteIdentityBudget, "ABSOLUTE_EXPIRY_MAX_IDENTITIES_PER_SHARD")
	env.text(&c.BackoffPolicy, "BACKOFF_POLICY")
	env.integer(&c.BackoffBaseSeconds, "BACKOFF_BASE_SECONDS")
	env.integer(&c.BackoffMaxSeconds, "BACKOFF_MAX_SECONDS")
	env.text(&c.WorkerJwksURL, "WORKER_JWKS_URL")
	env.text(&c.WorkerAudience, "WORKER_AUDIENCE")
	env.text(&c.WorkerIssuer, "WORKER_ISSUER")
	env.integer(&c.AllowedClockSkewSeconds, "ALLOWED_CLOCK_SKEW_SECONDS")
	env.text(&c.WebhookHmacSecret, "WEBHOOK_HMAC_SECRET")
	env.integer(&c.ResultWebhookMaxAttempts, "RESULT_WEBHOOK_MAX_ATTEMPTS")
	env.integer(&c.ResultWebhookBaseBackoffSeconds, "RESULT_WEBHOOK_BASE_BACKOFF_SECONDS")
	env.integer(&c.ResultWebhookMaxBackoffSeconds, "RESULT_WEBHOOK_MAX_BACKOFF_SECONDS")
	env.integer(&c.ResultWebhookWindowSeconds, "RESULT_WEBHOOK_WINDOW_SECONDS")
}

// applyDefaults fills every setting the file and the environment left empty.
func applyDefaults(c *Config) {
	if c.Port == 0 {
		c.Port = 8080
	}
	if c.TracingServiceName == "" {
		c.TracingServiceName = "codeq"
	}
	if strings.TrimSpace(c.TracingOtlpEndpoint) == "" {
		c.TracingOtlpEndpoint = "localhost:4317"
	}
	if c.TracingSampleRatio <= 0 || c.TracingSampleRatio > 1 {
		c.TracingSampleRatio = 1.0
	}
	if c.IdentityServiceURL == "" {
		c.IdentityServiceURL = DefaultIdentityServiceURL
	}
	if c.IdentityJwksURL == "" && c.IdentityServiceURL != "" {
		c.IdentityJwksURL = strings.TrimRight(c.IdentityServiceURL, "/") + "/v1/.well-known/jwks.json"
	}
	if c.IdentityIssuer == "" && c.IdentityServiceURL != "" {
		c.IdentityIssuer = strings.TrimRight(c.IdentityServiceURL, "/")
	}
	if c.Timezone == "" {
		c.Timezone = "America/Sao_Paulo"
	}
	if c.LogLevel == "" {
		c.LogLevel = logLevelInfo
	}
	if c.LogFormat == "" {
		c.LogFormat = logFormatJSON
	}
	if c.Env == "" {
		c.Env = envDev
	}
	if c.DefaultLeaseSeconds <= 0 {
		c.DefaultLeaseSeconds = 300
	}
	if c.RequeueInspectLimit <= 0 {
		c.RequeueInspectLimit = 200
	}
	if c.LocalArtifactsDir == "" {
		c.LocalArtifactsDir = "/tmp/codeq-artifacts"
	}
	if c.MaxAttemptsDefault <= 0 {
		c.MaxAttemptsDefault = 5
	}
	if c.MaxDeferralsDefault <= 0 {
		c.MaxDeferralsDefault = 1000
	}
	if c.BackoffBaseSeconds <= 0 {
		c.BackoffBaseSeconds = 5
	}
	if c.BackoffMaxSeconds <= 0 {
		c.BackoffMaxSeconds = 900
	}
	if c.BackoffPolicy == "" {
		c.BackoffPolicy = backoffPolicies[0]
	}
	if c.PersistenceProvider == "" {
		c.PersistenceProvider = providerPebble
	}
	if len(c.PersistenceConfig) == 0 {
		c.PersistenceConfig = json.RawMessage(`{"path":"/var/lib/codeq/pebble"}`)
	}
	if c.WorkerAudience == "" {
		c.WorkerAudience = "codeq-worker"
	}
	if c.AllowedClockSkewSeconds <= 0 {
		c.AllowedClockSkewSeconds = defaultClockSkewSeconds
	}
	if c.AbsoluteIdentityBudget == 0 {
		c.AbsoluteIdentityBudget = 1_000_000
	}
	applyCallbackDefaults(c)
	applyRateLimitDefaults(c)
}

// applyCallbackDefaults gives a callback a day to arrive (ADR 0026). The attempts
// have no limit of their own then, which 0 says, and the longest pause keeps them
// below a hundred.
func applyCallbackDefaults(c *Config) {
	c.ResultWebhookMaxAttempts = max(c.ResultWebhookMaxAttempts, 0)
	if c.ResultWebhookBaseBackoffSeconds <= 0 {
		c.ResultWebhookBaseBackoffSeconds = 2
	}
	if c.ResultWebhookMaxBackoffSeconds <= 0 {
		c.ResultWebhookMaxBackoffSeconds = 1800
	}
	if c.ResultWebhookWindowSeconds <= 0 {
		c.ResultWebhookWindowSeconds = 86_400
	}
}

// Validate reports every setting the server cannot run with, joined in one
// error: a ValueError each, and an UnknownKeyError for a key of
// persistenceConfig that is not one of its settings.
func (c *Config) Validate() error {
	return errors.Join(c.problems()...)
}

func (c *Config) problems() []error {
	errs := validateStorage(c)
	errs = append(errs, validateLimits(c)...)
	errs = append(errs, validateAudit(c)...)
	errs = append(errs, validateShutdown(c)...)
	errs = append(errs, validateMetrics(c)...)
	errs = append(errs, validateListeners(c)...)
	errs = append(errs, validateTLS(c)...)
	errs = append(errs, validateLogging(c)...)
	errs = append(errs, validateNames(c)...)
	errs = append(errs, validateIdentity(c)...)
	errs = append(errs, validatePersistence(c)...)
	return append(errs, validateRaft(c)...)
}

// backoffPolicies are the values backoffPolicy takes, the first one being the
// default. internal/backoff implements them, and has nothing to say about any
// other name but the default.
var backoffPolicies = []string{"exp_full_jitter", "exp_equal_jitter", "exponential", "linear", "fixed"}

// validateNames checks the settings that name something the server knows. An
// unknown name used to select a default: UTC, and exp_full_jitter.
func validateNames(c *Config) []error {
	var errs []error
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		errs = append(errs, &ValueError{Key: "timezone", Problem: fmt.Sprintf("%q is not a time zone; use an IANA name, such as America/Sao_Paulo or UTC", c.Timezone)})
	}
	if c.BackoffPolicy != "" && !slices.Contains(backoffPolicies, c.BackoffPolicy) {
		errs = append(errs, &ValueError{Key: "backoffPolicy", Problem: fmt.Sprintf("%q is not one of %s", c.BackoffPolicy, strings.Join(backoffPolicies, ", "))})
	}
	return errs
}

// validateListeners checks the form of what the server listens on. Whether a
// port is free is only known when it is opened.
func validateListeners(c *Config) []error {
	var errs []error
	if c.Port < 0 || c.Port > maxPort {
		errs = append(errs, &ValueError{Key: "port", Problem: fmt.Sprintf("%d is not a port number", c.Port)})
	}
	// The server trims the addresses of the streams and takes the one of Raft
	// as it is.
	addrs := []struct{ key, addr string }{
		{"workerStreamAddr", strings.TrimSpace(c.WorkerStreamAddr)},
		{"producerStreamAddr", strings.TrimSpace(c.ProducerStreamAddr)},
	}
	if c.Raft.Enabled && strings.TrimSpace(c.Raft.BindAddr) != "" {
		addrs = append(addrs, struct{ key, addr string }{"raft.bindAddr", c.Raft.BindAddr})
	}
	for _, a := range addrs {
		if problem := listenerProblem(a.addr); a.addr != "" && problem != "" {
			errs = append(errs, &ValueError{Key: a.key, Problem: fmt.Sprintf("%q %s", a.addr, problem)})
		}
	}
	return append(errs, validateAdvertised(c)...)
}

// validateAdvertised checks the addresses that clients are sent to. They dial them
// as they are, from machines that may know no names of ports.
func validateAdvertised(c *Config) []error {
	var errs []error
	for _, s := range []struct{ key, addr, listener, listens string }{
		{"workerStreamAdvertiseAddr", c.WorkerStreamAdvertiseAddr, "workerStreamAddr", c.WorkerStreamAddr},
		{"producerStreamAdvertiseAddr", c.ProducerStreamAdvertiseAddr, "producerStreamAddr", c.ProducerStreamAddr},
	} {
		addr := strings.TrimSpace(s.addr)
		if addr == "" {
			continue
		}
		if problem := advertisedProblem(addr); problem != "" {
			errs = append(errs, &ValueError{Key: s.key, Problem: fmt.Sprintf("%q %s", addr, problem)})
		}
		if strings.TrimSpace(s.listens) == "" {
			errs = append(errs, &ValueError{Key: s.key, Problem: "needs " + s.listener + ": without it this node takes no such streams"})
		}
	}
	return errs
}

// advertisedProblem says why no client can connect to addr.
func advertisedProblem(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || strings.TrimSpace(host) != host {
		return "is not host:port"
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return "is a wildcard address, which leads clients nowhere"
	}
	if number, err := strconv.Atoi(port); err != nil || number < 1 || number > maxPort {
		return "has an invalid port"
	}
	return ""
}

// listenerProblem says why no server can listen on addr. Whether this one can,
// because the host is one of its own and the port is free, only it can tell.
func listenerProblem(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || strings.TrimSpace(host) != host {
		return "is not host:port"
	}
	if _, err := net.LookupPort("tcp", port); err != nil {
		return "has an invalid port"
	}
	return ""
}

const maxPort = 65535

// The values env takes. An empty one, in a Config built in code, is held to
// the rules of prod.
const (
	envDev  = "dev"
	envProd = "prod"
)

// validateIdentity checks what the server needs to know its callers and to
// sign its calls.
func validateIdentity(c *Config) []error {
	var errs []error
	switch normalizeWord(c.Env) {
	case envDev, envProd, "":
	default:
		errs = append(errs, &ValueError{Key: "env", Problem: fmt.Sprintf("%q is not dev or prod", c.Env)})
	}
	if c.WorkerJwksURL != "" && !isHTTPURL(c.WorkerJwksURL) {
		errs = append(errs, &ValueError{Key: keyWorkerJwksURL, Problem: "must be a valid http(s) URL"})
	}
	if c.WorkerAudience == "" {
		errs = append(errs, &ValueError{Key: "workerAudience", Problem: "is required"})
	}
	if normalizeWord(c.Env) != envDev {
		errs = append(errs, missingInProd(c)...)
	}
	return errs
}

const keyWorkerJwksURL = "workerJwksUrl"

// missingInProd reports the settings of a real installation that are empty.
// In dev they may be.
func missingInProd(c *Config) []error {
	const (
		otherWorkerProvider   = "unless workerAuthProvider selects a provider other than jwks"
		otherProducerProvider = "unless producerAuthProvider selects a provider other than jwks"
	)
	workers := usesKeySet(c.WorkerAuthProvider, c.WorkerAuthConfig, c.workerKeySet())
	producers := usesKeySet(c.ProducerAuthProvider, c.ProducerAuthConfig, c.producerKeySet())
	webhooks := c.ResultWebhookWindowSeconds > 0
	var errs []error
	for _, setting := range []struct {
		needed     bool
		key, value string
		when       string
	}{
		{workers, keyWorkerJwksURL, c.WorkerJwksURL, otherWorkerProvider},
		{workers, "workerIssuer", c.WorkerIssuer, otherWorkerProvider},
		{producers, "identityJwksUrl", c.IdentityJwksURL, otherProducerProvider},
		{webhooks, "webhookHmacSecret", c.WebhookHmacSecret, "when webhooks are enabled"},
	} {
		if setting.needed && strings.TrimSpace(setting.value) == "" {
			errs = append(errs, &ValueError{Key: setting.key, Problem: "is required in prod " + setting.when})
		}
	}
	return errs
}

func isHTTPURL(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// usesKeySet reports whether a role needs the settings of a key set: its
// provider is jwks, or it has none and these settings are what selects one.
// A jwks provider with a block of its own does not read them, and neither
// does any other provider. settings is what the role's settings stand for:
// the loader puts it in block when there is no block.
func usesKeySet(provider string, block, settings json.RawMessage) bool {
	if provider == "" {
		return true
	}
	return provider == providerJWKS && (block == nil || bytes.Equal(block, settings))
}

func validatePersistence(c *Config) []error {
	if c.PersistenceProvider != "" && c.PersistenceProvider != providerPebble {
		return []error{&ValueError{
			Key:     "persistenceProvider",
			Problem: fmt.Sprintf("%q is not supported; CodeQ persists on pebble", c.PersistenceProvider),
		}}
	}
	_, errs := c.decodePebble()
	return errs
}

func validateRaft(c *Config) []error {
	var errs []error
	// The pin holds back a node without Raft too.
	if pin := c.Raft.MaxClusterVersion; pin != nil && *pin < 0 {
		errs = append(errs, &ValueError{Key: "raft.maxClusterVersion", Problem: fmt.Sprintf("%d is not a cluster version, which is 0 or above", *pin)})
	}
	if !c.Raft.Enabled {
		return errs
	}
	if strings.TrimSpace(c.Raft.SelfID) == "" {
		errs = append(errs, &ValueError{Key: "raft.selfId", Problem: "is required when raft is enabled"})
	}
	if strings.TrimSpace(c.Raft.BindAddr) == "" {
		errs = append(errs, &ValueError{Key: "raft.bindAddr", Problem: "is required when raft is enabled"})
	}
	if c.Raft.SelfID != "" && len(c.Raft.Peers) > 0 {
		if _, ok := c.Raft.Peers[c.Raft.SelfID]; !ok {
			errs = append(errs, &ValueError{Key: "raft.selfId", Problem: fmt.Sprintf("%q not present in raft.peers", c.Raft.SelfID)})
		}
	}
	if len(c.Raft.Peers) > 1 {
		errs = append(errs, validateRaftPeerAddrs(c.Raft.Peers)...)
	}
	errs = append(errs, validateRaftPeerDialAddrs(c.Raft)...)
	errs = append(errs, validateRaftJoin(c.Raft)...)
	errs = append(errs, validateProtocol(keyTopicCatalogProtocol, c.Raft.TopicCatalogProtocol)...)
	return append(errs, validateProtocol(keyScheduleCatalogProtocol, c.Raft.ScheduleCatalogProtocol)...)
}

// validateProtocol checks a setting that gates a replicated catalog.
func validateProtocol(key, protocol string) []error {
	if protocol = strings.TrimSpace(protocol); protocol == "" || protocol == "v1" {
		return nil
	}
	return []error{&ValueError{Key: key, Problem: fmt.Sprintf("%q is unsupported (expected v1 or empty)", protocol)}}
}

// validateRaftPeerAddrs requires every voter of a multi-voter group to have
// its own reachable address. A voter advertises its peer address as its vote
// identity and hashicorp/raft grants a second vote in one term to a candidate
// whose advertised address matches the recorded one, so two voters sharing
// an address (or announcing a wildcard such as "[::]:7000") can both win the
// same term.
func validateRaftPeerAddrs(peers map[string]string) []error {
	ids := make([]string, 0, len(peers))
	for id := range peers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var errs []error
	seen := make(map[string]string, len(peers))
	for _, id := range ids {
		addr := strings.TrimSpace(peers[id])
		key, problem := raftPeerAddrKey(addr)
		if problem != "" {
			errs = append(errs, &ValueError{Key: fmt.Sprintf("raft.peers[%s]", id), Problem: fmt.Sprintf("%q %s", addr, problem)})
			continue
		}
		if other, dup := seen[key]; dup {
			errs = append(errs, &ValueError{
				Key:     fmt.Sprintf("raft.peers[%s]", other),
				Problem: fmt.Sprintf("and raft.peers[%s] share address %q; each voter needs its own", id, addr),
			})
			continue
		}
		seen[key] = id
	}
	return errs
}

// validateRaftPeerDialAddrs requires raft.peerDialAddrs, when set, to give a
// dialable address for every peer except this node and for nothing else. A
// partial map would leave some links on the peers addresses, which is not
// what a caller that reroutes its links expects.
func validateRaftPeerDialAddrs(r RaftConfig) []error {
	if len(r.PeerDialAddrs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(r.Peers)+len(r.PeerDialAddrs))
	for id := range r.Peers {
		ids = append(ids, id)
	}
	for id := range r.PeerDialAddrs {
		if _, peer := r.Peers[id]; !peer {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	const key = "raft.peerDialAddrs"
	var errs []error
	for _, id := range ids {
		addr, set := r.PeerDialAddrs[id]
		_, peer := r.Peers[id]
		switch {
		case id == r.SelfID && set:
			errs = append(errs, &ValueError{Key: key, Problem: fmt.Sprintf("names this node, %s; it lists the other peers only", id)})
		case id == r.SelfID:
		case !peer:
			errs = append(errs, &ValueError{Key: key, Problem: fmt.Sprintf("names %s, which is not a peer in raft.peers", id)})
		case !set:
			errs = append(errs, &ValueError{Key: key, Problem: fmt.Sprintf("has no address for peer %s; when set it names every other peer", id)})
		default:
			if _, problem := raftPeerAddrKey(strings.TrimSpace(addr)); problem != "" {
				errs = append(errs, &ValueError{Key: fmt.Sprintf("%s[%s]", key, id), Problem: fmt.Sprintf("%q %s", addr, problem)})
			}
		}
	}
	return errs
}

// validateRaftJoin checks the settings of a node that joins a running cluster.
// The members dial the address it announces, so it needs one from its first
// start, and not only once there are several peers.
func validateRaftJoin(r RaftConfig) []error {
	if len(r.Join) == 0 {
		return nil
	}
	const key = "raft.join"
	var errs []error
	if r.Bootstrap {
		errs = append(errs, &ValueError{Key: key, Problem: "excludes raft.bootstrap: a node forms a cluster or joins one"})
	}
	for i, member := range r.Join {
		if u, err := url.Parse(member); err != nil || !isHTTPURL(member) || u.User != nil {
			errs = append(errs, &ValueError{Key: fmt.Sprintf("%s[%d]", key, i), Problem: "must be the HTTP base URL of a member, such as http://node-1:8080, without a user or password"})
		}
	}
	setting, own := "raft.bindAddr", strings.TrimSpace(r.BindAddr)
	if entry := r.Peers[r.SelfID]; r.MuxEnabled && entry != "" {
		setting, own = fmt.Sprintf("raft.peers[%s]", r.SelfID), strings.TrimSpace(entry)
	}
	if _, problem := raftPeerAddrKey(own); own != "" && problem != "" {
		errs = append(errs, &ValueError{Key: setting, Problem: fmt.Sprintf("%q %s; a node that joins needs an address the members can dial: "+
			"raft.bindAddr or, with raft.muxEnabled, its own entry in raft.peers", own, problem)})
	}
	return errs
}

// raftPeerAddrKey returns the case-insensitive identity of one voter's
// address, or what makes it unusable as a per-voter address.
func raftPeerAddrKey(addr string) (key, problem string) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "is not host:port"
	}
	if host == "" {
		return "", "has no host"
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return "", "is a wildcard address; each voter needs its own reachable address"
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > maxPort {
		return "", "has an invalid port"
	}
	return strings.ToLower(net.JoinHostPort(host, port)), ""
}
