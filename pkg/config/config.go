package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// providerPebble is the only persistence backend CodeQ opens.
const providerPebble = "pebble"

// Config is the server configuration: the YAML file, overlaid by environment
// variables, with defaults filled in. Validate reports every problem at once.
type Config struct {
	TopicControllerAuthorityURL string          `yaml:"topicControllerAuthorityUrl"`
	Port                        int             `yaml:"port"`
	RedisAddr                   string          `yaml:"redisAddr"`
	RedisPassword               string          `yaml:"redisPassword"`
	PersistenceProvider         string          `yaml:"persistenceProvider"`
	PersistenceConfig           json.RawMessage `yaml:"persistenceConfig"`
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
	ProducerAuthConfig          json.RawMessage `yaml:"producerAuthConfig"`
	Timezone                    string          `yaml:"timezone"`
	LogLevel                    string          `yaml:"logLevel"`
	LogFormat                   string          `yaml:"logFormat"`
	Env                         string          `yaml:"env"`
	// DevAllowRoleHeader lets a request whose token carries no role take its
	// role from the X-Role request header, so a local setup can reach the
	// administrative routes without an administrator token. It widens
	// access, so it is off unless set, whatever Env is; never enable it
	// outside development. The server logs a warning at startup while it is
	// on. Env DEV_ALLOW_ROLE_HEADER.
	DevAllowRoleHeader                 bool            `yaml:"devAllowRoleHeader"`
	DefaultLeaseSeconds                int             `yaml:"defaultLeaseSeconds"`
	RequeueInspectLimit                int             `yaml:"requeueInspectLimit"`
	LocalArtifactsDir                  string          `yaml:"localArtifactsDir"`
	MaxAttemptsDefault                 int             `yaml:"maxAttemptsDefault"`
	AbsoluteIdentityBudget             int             `yaml:"absoluteExpiryMaxIdentitiesPerShard"`
	BackoffPolicy                      string          `yaml:"backoffPolicy"`
	BackoffBaseSeconds                 int             `yaml:"backoffBaseSeconds"`
	BackoffMaxSeconds                  int             `yaml:"backoffMaxSeconds"`
	WorkerJwksURL                      string          `yaml:"workerJwksUrl"`
	WorkerAudience                     string          `yaml:"workerAudience"`
	WorkerIssuer                       string          `yaml:"workerIssuer"`
	WorkerAuthProvider                 string          `yaml:"workerAuthProvider"`
	WorkerAuthConfig                   json.RawMessage `yaml:"workerAuthConfig"`
	AllowedClockSkewSeconds            int             `yaml:"allowedClockSkewSeconds"`
	AllowProducerAsWorker              bool            `yaml:"allowProducerAsWorker"`
	WebhookHmacSecret                  string          `yaml:"webhookHmacSecret"`
	SubscriptionMinIntervalSeconds     int             `yaml:"subscriptionMinIntervalSeconds"`
	SubscriptionCleanupIntervalSeconds int             `yaml:"subscriptionCleanupIntervalSeconds"`
	ResultWebhookMaxAttempts           int             `yaml:"resultWebhookMaxAttempts"`
	ResultWebhookBaseBackoffSeconds    int             `yaml:"resultWebhookBaseBackoffSeconds"`
	ResultWebhookMaxBackoffSeconds     int             `yaml:"resultWebhookMaxBackoffSeconds"`
	RateLimit                          RateLimitConfig `yaml:"rateLimit"`
	Sharding                           ShardingConfig  `yaml:"sharding"`
	Cluster                            ClusterConfig   `yaml:"cluster"`
	Raft                               RaftConfig      `yaml:"raft"`
	Webhooks                           WebhooksConfig  `yaml:"webhooks"`
	Storage                            StorageConfig   `yaml:"storage"`
	Memory                             MemoryConfig    `yaml:"memory"`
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
}

// ClusterConfig wires a codeq node into a multi-node cluster. When Enabled
// is true the node opens a gRPC listener on GRPCAddr and consults Nodes for
// routing decisions; SelfID must match one of Nodes[].ID. Persistence must
// be set to "pebble" — clustering is meaningless against a shared backend.
type ClusterConfig struct {
	Enabled  bool              `yaml:"enabled"`
	SelfID   string            `yaml:"selfId"`
	GRPCAddr string            `yaml:"grpcAddr"` // local listen, e.g. ":9090"
	Nodes    []ClusterNodeSpec `yaml:"nodes"`
}

// ClusterNodeSpec is one entry in the cluster's static node list.
type ClusterNodeSpec struct {
	ID       string `yaml:"id"`
	GRPCAddr string `yaml:"grpcAddr"`
}

// ShardingConfig holds the sharding configuration for multi-shard deployments.
type ShardingConfig struct {
	Enabled         bool                          `yaml:"enabled"`
	DefaultShard    string                        `yaml:"defaultShard"`
	CommandMappings map[string]string             `yaml:"commandMappings"`
	TenantOverrides map[string]string             `yaml:"tenantOverrides"`
	Backends        map[string]ShardBackendConfig `yaml:"backends"`
}

// ShardBackendConfig holds connection parameters for a single shard backend.
type ShardBackendConfig struct {
	Address  string `yaml:"address"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
	PoolSize int    `yaml:"poolSize"`
}

// RaftConfig enables in-process raft replication on top of the embedded
// Pebble store (M1 of the raft work — see docs/woolly-stargazing-orbit
// plan). When Enabled is true, every Set/Delete/CommitBatch on the
// pebble repository layer flows through a raft.Apply and lands on every
// replica's Pebble via the FSM. Reads stay local (and may be stale on
// followers).
//
// SelfID must appear in Peers. BindAddr is the listen address for the
// raft TCP transport (separate from the gRPC / HTTP listeners).
// Bootstrap must be true on exactly ONE node during initial cluster
// formation; subsequent restarts ignore it because raft already has
// state on disk.
//
// Mutual exclusion: incompatible with Sharding.Enabled and with
// Cluster.Enabled (which is the static-ring model). Pick one.
// numShards > 1 is also disallowed for M1 (M2 swaps in multi-raft per
// shard).
type RaftConfig struct {
	Enabled   bool              `yaml:"enabled"`
	SelfID    string            `yaml:"selfId"`
	BindAddr  string            `yaml:"bindAddr"` // e.g. ":7000"
	Bootstrap bool              `yaml:"bootstrap"`
	Peers     map[string]string `yaml:"peers"` // id → bindAddr (including self)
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
	// leader's HTTP listener. Optional; status reports an empty URL
	// when a peer's HTTP addr isn't configured.
	PeerHTTPAddrs map[string]string `yaml:"peerHTTPAddrs"`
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
	// TopicCatalogProtocol gates replicated QueueTopic writes during rolling
	// upgrades. Empty keeps the Raft catalog fail closed; "v1" enables it.
	TopicCatalogProtocol string `yaml:"topicCatalogProtocol"`
	// ScheduleCatalogProtocol gates replicated recurring schedules during
	// rolling upgrades. Empty keeps schedules fail closed (503, no firing);
	// "v1" enables them once every peer runs a compatible build.
	ScheduleCatalogProtocol string `yaml:"scheduleCatalogProtocol"`
	// SnapshotRetain is how many FSM snapshots each voter keeps on disk.
	// 0 (default) is auto: 1 on data volumes of at most 1 GiB, else 2.
	// Env RAFT_SNAPSHOT_RETAIN.
	SnapshotRetain int `yaml:"snapshotRetain"`
	// TrailingLogs is how many applied entries survive log compaction
	// after a snapshot (default 2048). Env RAFT_TRAILING_LOGS.
	TrailingLogs int `yaml:"trailingLogs"`
}

// RateLimitConfig holds one token bucket per kind of caller. A bucket with
// zero RequestsPerMinute is disabled.
type RateLimitConfig struct {
	Producer RateLimitBucketConfig `yaml:"producer"`
	Worker   RateLimitBucketConfig `yaml:"worker"`
	Webhook  RateLimitBucketConfig `yaml:"webhook"`
	Admin    RateLimitBucketConfig `yaml:"admin"`
}

// RateLimitBucketConfig is the refill rate and burst of one token bucket.
type RateLimitBucketConfig struct {
	RequestsPerMinute int `yaml:"requestsPerMinute"`
	BurstSize         int `yaml:"burstSize"`
}

// LoadConfig reads the YAML file at filePath, then applies environment
// overrides and defaults. A missing file is an error; see LoadConfigOptional.
func LoadConfig(filePath string) (*Config, error) {
	// #nosec G304 -- filePath is explicitly selected by the operator at startup.
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	applyEnvAndDefaults(&c)
	return &c, nil
}

// LoadConfigOptional loads configuration from a YAML file if present, then applies env overrides and defaults.
// If filePath is empty or the file does not exist, it still returns a usable config based on env+defaults.
func LoadConfigOptional(filePath string) (*Config, error) {
	var c Config
	if strings.TrimSpace(filePath) != "" {
		// #nosec G304 -- filePath is explicitly selected by the operator at startup.
		data, err := os.ReadFile(filePath)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, err
			}
		} else {
			if err := yaml.Unmarshal(data, &c); err != nil {
				return nil, err
			}
		}
	}

	applyEnvAndDefaults(&c)
	return &c, nil
}

// applyEnvAndDefaults overlays environment variables on the loaded file and
// then fills defaults. Order matters: an override must land before the
// default that would otherwise replace an empty value.
func applyEnvAndDefaults(c *Config) {
	applyServerEnv(c)
	applyClusterEnv(c)
	applyRaftEnv(c)
	applyTracingEnv(c)
	applyIdentityEnv(c)
	applyTaskPolicyEnv(c)
	applyDefaults(c)
	applyStorageEnvAndDefaults(c)
	applyWebhooksEnvAndDefaults(c)

	slog.Info("configuration loaded",
		"port", c.Port, "persistence", c.PersistenceProvider, "identity", c.IdentityServiceURL,
		"timezone", c.Timezone, "leaseSeconds", c.DefaultLeaseSeconds, "inspectLimit", c.RequeueInspectLimit)

	// Backward compatibility: auto-configure auth providers if not explicitly set
	if c.ProducerAuthProvider == "" && c.IdentityJwksURL != "" {
		c.ProducerAuthProvider = "jwks"
		if c.ProducerAuthConfig == nil {
			cfg := map[string]any{
				"jwksUrl":     c.IdentityJwksURL,
				"issuer":      c.IdentityIssuer,
				"audience":    c.IdentityAudience,
				"clockSkew":   time.Duration(c.AllowedClockSkewSeconds) * time.Second,
				"httpTimeout": 5 * time.Second,
			}
			c.ProducerAuthConfig, _ = json.Marshal(cfg)
		}
	}

	if c.WorkerAuthProvider == "" && c.WorkerJwksURL != "" {
		c.WorkerAuthProvider = "jwks"
		if c.WorkerAuthConfig == nil {
			cfg := map[string]any{
				"jwksUrl":     c.WorkerJwksURL,
				"issuer":      c.WorkerIssuer,
				"audience":    c.WorkerAudience,
				"clockSkew":   time.Duration(c.AllowedClockSkewSeconds) * time.Second,
				"httpTimeout": 5 * time.Second,
			}
			c.WorkerAuthConfig, _ = json.Marshal(cfg)
		}
	}
}

// applyServerEnv reads the listener and persistence overrides.
func applyServerEnv(c *Config) {
	if v := os.Getenv("PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			c.Port = p
		}
	}
	if v := os.Getenv("PERSISTENCE_PROVIDER"); v != "" {
		c.PersistenceProvider = v
	}
	if v := os.Getenv("PERSISTENCE_CONFIG"); v != "" {
		c.PersistenceConfig = json.RawMessage(v)
	}
	if v := os.Getenv("DEV_ALLOW_ROLE_HEADER"); v != "" {
		c.DevAllowRoleHeader = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("WORKER_STREAM_ADDR"); v != "" {
		c.WorkerStreamAddr = v
	}
	if v := os.Getenv("PRODUCER_STREAM_ADDR"); v != "" {
		c.ProducerStreamAddr = v
	}
}

// applyClusterEnv reads the cluster overrides.
func applyClusterEnv(c *Config) {
	// Cluster overrides. CLUSTER_NODES is "id1=addr1,id2=addr2,..." which
	// is friendlier in env vars / docker compose than nested YAML.
	if v := os.Getenv("CLUSTER_ENABLED"); v != "" {
		c.Cluster.Enabled = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("CLUSTER_SELF_ID"); v != "" {
		c.Cluster.SelfID = v
	}
	if v := os.Getenv("CLUSTER_GRPC_ADDR"); v != "" {
		c.Cluster.GRPCAddr = v
	}
	if v := os.Getenv("CLUSTER_NODES"); v != "" {
		nodes := make([]ClusterNodeSpec, 0)
		for _, pair := range strings.Split(v, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			eq := strings.Index(pair, "=")
			if eq <= 0 || eq == len(pair)-1 {
				continue
			}
			nodes = append(nodes, ClusterNodeSpec{
				ID:       strings.TrimSpace(pair[:eq]),
				GRPCAddr: strings.TrimSpace(pair[eq+1:]),
			})
		}
		if len(nodes) > 0 {
			c.Cluster.Nodes = nodes
		}
	}
}

// applyRaftEnv reads the Raft overrides.
func applyRaftEnv(c *Config) {
	// Raft overrides. RAFT_PEERS uses the same "id=addr,id=addr,..."
	// shape as CLUSTER_NODES so deployment manifests look consistent.
	if v := os.Getenv("RAFT_ENABLED"); v != "" {
		c.Raft.Enabled = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("RAFT_SELF_ID"); v != "" {
		c.Raft.SelfID = v
	}
	if v := os.Getenv("RAFT_BIND_ADDR"); v != "" {
		c.Raft.BindAddr = v
	}
	if v := os.Getenv("RAFT_BOOTSTRAP"); v != "" {
		c.Raft.Bootstrap = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("RAFT_PEERS"); v != "" {
		peers := make(map[string]string)
		for _, pair := range strings.Split(v, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			eq := strings.Index(pair, "=")
			if eq <= 0 || eq == len(pair)-1 {
				continue
			}
			peers[strings.TrimSpace(pair[:eq])] = strings.TrimSpace(pair[eq+1:])
		}
		if len(peers) > 0 {
			c.Raft.Peers = peers
		}
	}
	if v := os.Getenv("RAFT_PEER_HTTP_ADDRS"); v != "" {
		http := make(map[string]string)
		for _, pair := range strings.Split(v, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			eq := strings.Index(pair, "=")
			if eq <= 0 || eq == len(pair)-1 {
				continue
			}
			http[strings.TrimSpace(pair[:eq])] = strings.TrimSpace(pair[eq+1:])
		}
		if len(http) > 0 {
			c.Raft.PeerHTTPAddrs = http
		}
	}
	if dial := parseIDAddrPairs(os.Getenv("RAFT_PEER_DIAL_ADDRS")); len(dial) > 0 {
		c.Raft.PeerDialAddrs = dial
	}
	if v := os.Getenv("RAFT_HEARTBEAT_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Raft.HeartbeatMS = n
		}
	}
	if v := os.Getenv("RAFT_ELECTION_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Raft.ElectionMS = n
		}
	}
	if v := os.Getenv("RAFT_LEADER_LEASE_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Raft.LeaderLeaseMS = n
		}
	}
	if v := os.Getenv("RAFT_COMMIT_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Raft.CommitMS = n
		}
	}
	if v := os.Getenv("RAFT_APPLY_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Raft.ApplyTimeoutSeconds = n
		}
	}
	if v := os.Getenv("RAFT_MUX_ENABLED"); v != "" {
		c.Raft.MuxEnabled = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("RAFT_TOPIC_CATALOG_PROTOCOL"); v != "" {
		c.Raft.TopicCatalogProtocol = strings.TrimSpace(v)
	}
	if v := os.Getenv("RAFT_SCHEDULE_CATALOG_PROTOCOL"); v != "" {
		c.Raft.ScheduleCatalogProtocol = strings.TrimSpace(v)
	}
}

// parseIDAddrPairs reads "id=addr,id=addr,...", the shape RAFT_PEERS uses.
// Malformed pairs are dropped, as they are there.
func parseIDAddrPairs(v string) map[string]string {
	out := make(map[string]string)
	for _, pair := range strings.Split(v, ",") {
		id, addr, ok := strings.Cut(strings.TrimSpace(pair), "=")
		id, addr = strings.TrimSpace(id), strings.TrimSpace(addr)
		if !ok || id == "" || addr == "" {
			continue
		}
		out[id] = addr
	}
	return out
}

// applyTracingEnv reads the tracing overrides; the CODEQ-specific variable wins over the generic OTEL_ one.
func applyTracingEnv(c *Config) {
	if v := os.Getenv("TRACING_ENABLED"); v != "" {
		c.TracingEnabled = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("TRACING_SERVICE_NAME"); v != "" {
		c.TracingServiceName = v
	} else if v := os.Getenv("OTEL_SERVICE_NAME"); v != "" {
		c.TracingServiceName = v
	}
	if v := os.Getenv("TRACING_OTLP_ENDPOINT"); v != "" {
		c.TracingOtlpEndpoint = v
	} else if v := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); v != "" {
		c.TracingOtlpEndpoint = v
	}
	if v := os.Getenv("TRACING_OTLP_INSECURE"); v != "" {
		c.TracingOtlpInsecure = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	} else if v := os.Getenv("OTEL_EXPORTER_OTLP_INSECURE"); v != "" {
		c.TracingOtlpInsecure = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("TRACING_SAMPLE_RATIO"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			c.TracingSampleRatio = f
		}
	}
}

// applyIdentityEnv reads the identity, auth provider and artifact overrides.
func applyIdentityEnv(c *Config) {
	if v := os.Getenv("IDENTITY_SERVICE_URL"); v != "" {
		c.IdentityServiceURL = v
	}
	if v := os.Getenv("IDENTITY_SERVICE_API_KEY"); v != "" {
		c.IdentityServiceApiKey = v
	}
	if v := os.Getenv("IDENTITY_JWKS_URL"); v != "" {
		c.IdentityJwksURL = v
	}
	if v := os.Getenv("IDENTITY_ISSUER"); v != "" {
		c.IdentityIssuer = v
	}
	if v := os.Getenv("IDENTITY_AUDIENCE"); v != "" {
		c.IdentityAudience = v
	}
	if v := os.Getenv("TOPIC_CONTROLLER_AUTHORITY_URL"); v != "" {
		c.TopicControllerAuthorityURL = v
	}
	if v := os.Getenv("PRODUCER_AUTH_PROVIDER"); v != "" {
		c.ProducerAuthProvider = v
	}
	if v := os.Getenv("PRODUCER_AUTH_CONFIG"); v != "" {
		c.ProducerAuthConfig = json.RawMessage(v)
	}
	if v := os.Getenv("WORKER_AUTH_PROVIDER"); v != "" {
		c.WorkerAuthProvider = v
	}
	if v := os.Getenv("WORKER_AUTH_CONFIG"); v != "" {
		c.WorkerAuthConfig = json.RawMessage(v)
	}
	if v := os.Getenv("LOCAL_ARTIFACTS_DIR"); v != "" {
		c.LocalArtifactsDir = v
	}
}

// applyTaskPolicyEnv reads the retry, lease, webhook and subscription overrides.
func applyTaskPolicyEnv(c *Config) {
	if v := os.Getenv("MAX_ATTEMPTS_DEFAULT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.MaxAttemptsDefault = n
		}
	}
	if v := os.Getenv("ABSOLUTE_EXPIRY_MAX_IDENTITIES_PER_SHARD"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.AbsoluteIdentityBudget = n
		} else {
			c.AbsoluteIdentityBudget = -1
		}
	}
	if v := os.Getenv("BACKOFF_POLICY"); v != "" {
		c.BackoffPolicy = v
	}
	if v := os.Getenv("BACKOFF_BASE_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.BackoffBaseSeconds = n
		}
	}
	if v := os.Getenv("BACKOFF_MAX_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.BackoffMaxSeconds = n
		}
	}
	if v := os.Getenv("WORKER_JWKS_URL"); v != "" {
		c.WorkerJwksURL = v
	}
	if v := os.Getenv("WORKER_AUDIENCE"); v != "" {
		c.WorkerAudience = v
	}
	if v := os.Getenv("WORKER_ISSUER"); v != "" {
		c.WorkerIssuer = v
	}
	if v := os.Getenv("ALLOWED_CLOCK_SKEW_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.AllowedClockSkewSeconds = n
		}
	}
	if v := os.Getenv("ALLOW_PRODUCER_AS_WORKER"); v != "" {
		c.AllowProducerAsWorker = strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
	}
	if v := os.Getenv("WEBHOOK_HMAC_SECRET"); v != "" {
		c.WebhookHmacSecret = v
	}
	if v := os.Getenv("SUBSCRIPTION_MIN_INTERVAL_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.SubscriptionMinIntervalSeconds = n
		}
	}
	if v := os.Getenv("SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.SubscriptionCleanupIntervalSeconds = n
		}
	}
	if v := os.Getenv("RESULT_WEBHOOK_MAX_ATTEMPTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.ResultWebhookMaxAttempts = n
		}
	}
	if v := os.Getenv("RESULT_WEBHOOK_BASE_BACKOFF_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.ResultWebhookBaseBackoffSeconds = n
		}
	}
	if v := os.Getenv("RESULT_WEBHOOK_MAX_BACKOFF_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.ResultWebhookMaxBackoffSeconds = n
		}
	}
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
		slog.Warn("identityServiceUrl is not set; using the default")
		c.IdentityServiceURL = "http://api.codecompany.ai"
	}
	if c.IdentityServiceApiKey == "" {
		slog.Warn("identityServiceApiKey is not set; acceptable in dev only")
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
		c.LogLevel = "info"
	}
	if c.LogFormat == "" {
		c.LogFormat = "json"
	}
	if c.Env == "" {
		c.Env = "dev"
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
	if c.BackoffBaseSeconds <= 0 {
		c.BackoffBaseSeconds = 5
	}
	if c.BackoffMaxSeconds <= 0 {
		c.BackoffMaxSeconds = 900
	}
	if c.BackoffPolicy == "" {
		c.BackoffPolicy = "exp_full_jitter"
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
		c.AllowedClockSkewSeconds = 60
	}
	if c.SubscriptionMinIntervalSeconds <= 0 {
		c.SubscriptionMinIntervalSeconds = 5
	}
	if c.AbsoluteIdentityBudget == 0 {
		c.AbsoluteIdentityBudget = 1_000_000
	}
	if c.SubscriptionCleanupIntervalSeconds <= 0 {
		c.SubscriptionCleanupIntervalSeconds = 60
	}
	if c.ResultWebhookMaxAttempts <= 0 {
		c.ResultWebhookMaxAttempts = 5
	}
	if c.ResultWebhookBaseBackoffSeconds <= 0 {
		c.ResultWebhookBaseBackoffSeconds = 2
	}
	if c.ResultWebhookMaxBackoffSeconds <= 0 {
		c.ResultWebhookMaxBackoffSeconds = 60
	}

	// Rate limiting is disabled by default unless explicitly configured.
	if c.RateLimit.Producer.RequestsPerMinute < 0 {
		c.RateLimit.Producer.RequestsPerMinute = 0
	}
	if c.RateLimit.Producer.BurstSize < 0 {
		c.RateLimit.Producer.BurstSize = 0
	}
	if c.RateLimit.Worker.RequestsPerMinute < 0 {
		c.RateLimit.Worker.RequestsPerMinute = 0
	}
	if c.RateLimit.Worker.BurstSize < 0 {
		c.RateLimit.Worker.BurstSize = 0
	}
	if c.RateLimit.Webhook.RequestsPerMinute < 0 {
		c.RateLimit.Webhook.RequestsPerMinute = 0
	}
	if c.RateLimit.Webhook.BurstSize < 0 {
		c.RateLimit.Webhook.BurstSize = 0
	}
	if c.RateLimit.Admin.RequestsPerMinute < 0 {
		c.RateLimit.Admin.RequestsPerMinute = 0
	}
	if c.RateLimit.Admin.BurstSize < 0 {
		c.RateLimit.Admin.BurstSize = 0
	}
}

func (c *Config) Validate() error {
	if c.AbsoluteIdentityBudget < 0 {
		return errors.New("absoluteExpiryMaxIdentitiesPerShard must be positive")
	}
	errs := validateStorage(c)
	env := strings.ToLower(strings.TrimSpace(c.Env))
	dev := env == "dev"

	if c.WorkerJwksURL == "" {
		if !dev {
			errs = append(errs, "workerJwksUrl is required in non-dev")
		}
	} else {
		u, err := url.Parse(c.WorkerJwksURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, "workerJwksUrl must be a valid http(s) URL")
		}
	}
	if c.WorkerIssuer == "" && !dev {
		errs = append(errs, "workerIssuer is required in non-dev")
	}
	if c.WorkerAudience == "" {
		errs = append(errs, "workerAudience is required")
	}
	if c.IdentityJwksURL == "" && !dev {
		errs = append(errs, "identityJwksUrl is required in non-dev")
	}

	webhooksEnabled := c.SubscriptionMinIntervalSeconds > 0 || c.ResultWebhookMaxAttempts > 0
	if webhooksEnabled && strings.TrimSpace(c.WebhookHmacSecret) == "" && !dev {
		errs = append(errs, "webhookHmacSecret is required when webhooks are enabled")
	}

	// Validate sharding configuration
	if c.Sharding.Enabled && len(c.Sharding.Backends) > 0 {
		defaultShard := c.Sharding.DefaultShard
		if defaultShard == "" {
			defaultShard = "default"
		}
		if _, ok := c.Sharding.Backends[defaultShard]; !ok {
			errs = append(errs, fmt.Sprintf("default shard %q not found in sharding backends", defaultShard))
		}
		for cmd, shardID := range c.Sharding.CommandMappings {
			if _, ok := c.Sharding.Backends[shardID]; !ok {
				errs = append(errs, fmt.Sprintf("command %s maps to undefined shard backend %q", cmd, shardID))
			}
		}
		for tenant, shardID := range c.Sharding.TenantOverrides {
			if _, ok := c.Sharding.Backends[shardID]; !ok {
				errs = append(errs, fmt.Sprintf("tenant %s override maps to undefined shard backend %q", tenant, shardID))
			}
		}
		for name, backend := range c.Sharding.Backends {
			if strings.TrimSpace(backend.Address) == "" {
				errs = append(errs, fmt.Sprintf("shard backend %q has empty address", name))
			}
		}
	}

	provider := c.PersistenceProvider
	if provider == "" {
		provider = providerPebble
	}
	if provider != providerPebble {
		errs = append(errs, fmt.Sprintf("persistenceProvider %q is not supported; CodeQ persists on pebble", c.PersistenceProvider))
	}

	if c.Raft.Enabled {
		if c.Cluster.Enabled {
			errs = append(errs, "raft.enabled and cluster.enabled are mutually exclusive")
		}
		if c.Sharding.Enabled {
			errs = append(errs, "raft.enabled and sharding.enabled are mutually exclusive")
		}
		if strings.TrimSpace(c.Raft.SelfID) == "" {
			errs = append(errs, "raft.selfId is required when raft is enabled")
		}
		if strings.TrimSpace(c.Raft.BindAddr) == "" {
			errs = append(errs, "raft.bindAddr is required when raft is enabled")
		}
		if c.Raft.SelfID != "" && len(c.Raft.Peers) > 0 {
			if _, ok := c.Raft.Peers[c.Raft.SelfID]; !ok {
				errs = append(errs, fmt.Sprintf("raft.selfId %q not present in raft.peers", c.Raft.SelfID))
			}
		}
		if len(c.Raft.Peers) > 1 {
			errs = append(errs, validateRaftPeerAddrs(c.Raft.Peers)...)
		}
		errs = append(errs, validateRaftPeerDialAddrs(c.Raft)...)
		if protocol := strings.TrimSpace(c.Raft.TopicCatalogProtocol); protocol != "" && protocol != "v1" {
			errs = append(errs, fmt.Sprintf("raft.topicCatalogProtocol %q is unsupported (expected v1 or empty)", protocol))
		}
		if protocol := strings.TrimSpace(c.Raft.ScheduleCatalogProtocol); protocol != "" && protocol != "v1" {
			errs = append(errs, fmt.Sprintf("raft.scheduleCatalogProtocol %q is unsupported (expected v1 or empty)", protocol))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("config validation failed: %s", strings.Join(errs, "; "))
	}
	return nil
}

// validateRaftPeerAddrs requires every voter of a multi-voter group to have
// its own reachable address. A voter advertises its peer address as its vote
// identity and hashicorp/raft grants a second vote in one term to a candidate
// whose advertised address matches the recorded one, so two voters sharing
// an address (or announcing a wildcard such as "[::]:7000") can both win the
// same term.
func validateRaftPeerAddrs(peers map[string]string) []string {
	ids := make([]string, 0, len(peers))
	for id := range peers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var errs []string
	seen := make(map[string]string, len(peers))
	for _, id := range ids {
		addr := strings.TrimSpace(peers[id])
		key, problem := raftPeerAddrKey(addr)
		if problem != "" {
			errs = append(errs, fmt.Sprintf("raft.peers[%s] %q %s", id, addr, problem))
			continue
		}
		if other, dup := seen[key]; dup {
			errs = append(errs, fmt.Sprintf("raft.peers[%s] and raft.peers[%s] share address %q; each voter needs its own", other, id, addr))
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
func validateRaftPeerDialAddrs(r RaftConfig) []string {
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
	var errs []string
	for _, id := range ids {
		addr, set := r.PeerDialAddrs[id]
		_, peer := r.Peers[id]
		switch {
		case id == r.SelfID && set:
			errs = append(errs, fmt.Sprintf("raft.peerDialAddrs[%s] names this node; it lists the other peers only", id))
		case id == r.SelfID:
		case !peer:
			errs = append(errs, fmt.Sprintf("raft.peerDialAddrs[%s] is not a peer in raft.peers", id))
		case !set:
			errs = append(errs, fmt.Sprintf("raft.peerDialAddrs has no address for peer %s; when set it names every other peer", id))
		default:
			if _, problem := raftPeerAddrKey(strings.TrimSpace(addr)); problem != "" {
				errs = append(errs, fmt.Sprintf("raft.peerDialAddrs[%s] %q %s", id, addr, problem))
			}
		}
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
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return "", "has an invalid port"
	}
	return strings.ToLower(net.JoinHostPort(host, port)), ""
}
