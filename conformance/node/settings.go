package node

import (
	"encoding/json"

	"gopkg.in/yaml.v3"
)

// The names, the keys and the defaults of these settings are those of the configuration file of the server.
// This is a list of its own because pkg/config goes with the server in Go (ADR 0032).

// Settings is the configuration of a server, as its YAML file has it.
type Settings struct {
	TopicControllerAuthorityURL     string            `yaml:"topicControllerAuthorityUrl"`
	Port                            int               `yaml:"port"`
	BindAddr                        string            `yaml:"bindAddr"`
	PersistenceProvider             string            `yaml:"persistenceProvider"`
	PersistenceConfig               json.RawMessage   `yaml:"-"`
	TracingEnabled                  bool              `yaml:"tracingEnabled"`
	TracingServiceName              string            `yaml:"tracingServiceName"`
	TracingOtlpEndpoint             string            `yaml:"tracingOtlpEndpoint"`
	TracingOtlpInsecure             bool              `yaml:"tracingOtlpInsecure"`
	TracingSampleRatio              float64           `yaml:"tracingSampleRatio"`
	IdentityServiceURL              string            `yaml:"identityServiceUrl"`
	IdentityJwksURL                 string            `yaml:"identityJwksUrl"`
	IdentityIssuer                  string            `yaml:"identityIssuer"`
	IdentityAudience                string            `yaml:"identityAudience"`
	ProducerAuthProvider            string            `yaml:"producerAuthProvider"`
	ProducerAuthConfig              json.RawMessage   `yaml:"-"`
	Timezone                        string            `yaml:"timezone"`
	LogLevel                        string            `yaml:"logLevel"`
	LogFormat                       string            `yaml:"logFormat"`
	AccessLog                       bool              `yaml:"accessLog"`
	Env                             string            `yaml:"env"`
	DevAllowRoleHeader              bool              `yaml:"devAllowRoleHeader"`
	DefaultLeaseSeconds             int               `yaml:"defaultLeaseSeconds"`
	RequeueInspectLimit             int               `yaml:"requeueInspectLimit"`
	MaxAttemptsDefault              int               `yaml:"maxAttemptsDefault"`
	MaxDeferralsDefault             int               `yaml:"maxDeferralsDefault"`
	AbsoluteIdentityBudget          int               `yaml:"absoluteExpiryMaxIdentitiesPerShard"`
	BackoffPolicy                   string            `yaml:"backoffPolicy"`
	BackoffBaseSeconds              int               `yaml:"backoffBaseSeconds"`
	BackoffMaxSeconds               int               `yaml:"backoffMaxSeconds"`
	WorkerJwksURL                   string            `yaml:"workerJwksUrl"`
	WorkerAudience                  string            `yaml:"workerAudience"`
	WorkerIssuer                    string            `yaml:"workerIssuer"`
	WorkerAuthProvider              string            `yaml:"workerAuthProvider"`
	WorkerAuthConfig                json.RawMessage   `yaml:"-"`
	WebhookHmacSecret               string            `yaml:"webhookHmacSecret"`
	ResultWebhookMaxAttempts        int               `yaml:"resultWebhookMaxAttempts"`
	ResultWebhookBaseBackoffSeconds int               `yaml:"resultWebhookBaseBackoffSeconds"`
	ResultWebhookMaxBackoffSeconds  int               `yaml:"resultWebhookMaxBackoffSeconds"`
	ResultWebhookWindowSeconds      int               `yaml:"resultWebhookWindowSeconds"`
	RateLimit                       RateLimitSettings `yaml:"rateLimit"`
	Raft                            RaftSettings      `yaml:"raft"`
	TLS                             TLSSettings       `yaml:"tls"`
	Webhooks                        WebhookSettings   `yaml:"webhooks"`
	Limits                          LimitSettings     `yaml:"limits"`
	Audit                           AuditSettings     `yaml:"audit"`
	Shutdown                        ShutdownSettings  `yaml:"shutdown"`
	Metrics                         MetricSettings    `yaml:"metrics"`
	Storage                         StorageSettings   `yaml:"storage"`
	Memory                          MemorySettings    `yaml:"memory"`
	Console                         ConsoleSettings   `yaml:"console"`
	WorkerStreamAddr                string            `yaml:"workerStreamAddr"`
	ProducerStreamAddr              string            `yaml:"producerStreamAddr"`
	WorkerStreamAdvertiseAddr       string            `yaml:"workerStreamAdvertiseAddr"`
	ProducerStreamAdvertiseAddr     string            `yaml:"producerStreamAdvertiseAddr"`
}

// RaftSettings makes a server a node of a cluster.
type RaftSettings struct {
	Enabled             bool              `yaml:"enabled"`
	SelfID              string            `yaml:"selfId"`
	BindAddr            string            `yaml:"bindAddr"`
	Bootstrap           bool              `yaml:"bootstrap"`
	Peers               map[string]string `yaml:"peers"`
	Join                []string          `yaml:"join"`
	MuxEnabled          bool              `yaml:"muxEnabled"`
	PeerHTTPAddrs       map[string]string `yaml:"peerHTTPAddrs"`
	PeerHTTPCAFile      string            `yaml:"peerHTTPCAFile"`
	AllowInsecure       bool              `yaml:"allowInsecure"`
	KeepLeadersTogether *bool             `yaml:"keepLeadersTogether"`
	PeerDialAddrs       map[string]string `yaml:"peerDialAddrs"`
	HeartbeatMS         int               `yaml:"heartbeatMS"`
	ElectionMS          int               `yaml:"electionMS"`
	LeaderLeaseMS       int               `yaml:"leaderLeaseMS"`
	CommitMS            int               `yaml:"commitMS"`
	ApplyTimeoutSeconds int               `yaml:"applyTimeoutSeconds"`
	SnapshotRetain      int               `yaml:"snapshotRetain"`
	TrailingLogs        int               `yaml:"trailingLogs"`
}

// RateLimitSettings has the rate of each kind of request.
type RateLimitSettings struct {
	Producer RateLimitBucket `yaml:"producer"`
	Worker   RateLimitBucket `yaml:"worker"`
	Webhook  RateLimitBucket `yaml:"webhook"`
	Admin    RateLimitBucket `yaml:"admin"`
}

// RateLimitBucket is one rate.
type RateLimitBucket struct {
	RequestsPerMinute int `yaml:"requestsPerMinute"`
	BurstSize         int `yaml:"burstSize"`
}

// TLSSettings has the certificates of each listener.
type TLSSettings struct {
	Default        TLSListener `yaml:"default"`
	HTTP           TLSListener `yaml:"http"`
	WorkerStream   TLSListener `yaml:"workerStream"`
	ProducerStream TLSListener `yaml:"producerStream"`
	Raft           TLSRaft     `yaml:"raft"`
}

// TLSListener has the certificate of a listener, and which clients it lets in.
type TLSListener struct {
	CertFile     string `yaml:"certFile"`
	KeyFile      string `yaml:"keyFile"`
	ClientCAFile string `yaml:"clientCAFile"`
	ClientAuth   string `yaml:"clientAuth"`
	MinVersion   string `yaml:"minVersion"`
}

// TLSRaft is how the nodes of a cluster trust each other.
type TLSRaft struct {
	TLSListener `yaml:",inline"`
	Mode        string `yaml:"mode"`
	DialTLS     bool   `yaml:"dialTLS"`
}

// WebhookSettings says whom the server may call.
type WebhookSettings struct {
	AllowedSchemes      []string `yaml:"allowedSchemes"`
	AllowedHosts        []string `yaml:"allowedHosts"`
	DenyPrivateNetworks *bool    `yaml:"denyPrivateNetworks"`
}

// LimitSettings bounds what a request can ask for.
type LimitSettings struct {
	MaxBodyBytes               int64  `yaml:"maxBodyBytes"`
	MaxDelaySeconds            int    `yaml:"maxDelaySeconds"`
	MaxLeaseSeconds            int    `yaml:"maxLeaseSeconds"`
	MaxCreateBatch             int    `yaml:"maxCreateBatch"`
	MaxResultBatch             int    `yaml:"maxResultBatch"`
	MaxClaimBatch              int    `yaml:"maxClaimBatch"`
	MinScheduleIntervalSeconds int    `yaml:"minScheduleIntervalSeconds"`
	TenantMaxInFlight          int    `yaml:"tenantMaxInFlight"`
	MaxReadyPerStream          *int64 `yaml:"maxReadyPerStream"`
	MaxQueuedPerQueue          int64  `yaml:"maxQueuedPerQueue"`
	MaxSchedulesPerTenant      int64  `yaml:"maxSchedulesPerTenant"`
	MaxTopicsPerTenant         int64  `yaml:"maxTopicsPerTenant"`
	MaxSubscriptionsPerTopic   int64  `yaml:"maxSubscriptionsPerTopic"`
}

// AuditSettings says how long the audit trail is kept.
type AuditSettings struct {
	RetentionSeconds int `yaml:"retentionSeconds"`
}

// ShutdownSettings says how long a server may take to stop.
type ShutdownSettings struct {
	GracePeriodSeconds int `yaml:"gracePeriodSeconds"`
}

// MetricSettings bounds the metrics of the queues.
type MetricSettings struct {
	MaxSeries             int  `yaml:"maxSeries"`
	TenantLabel           bool `yaml:"tenantLabel"`
	SampleIntervalSeconds int  `yaml:"sampleIntervalSeconds"`
}

// StorageSettings says when a disk is full.
type StorageSettings struct {
	AdmissionMaxUsedFraction float64 `yaml:"admissionMaxUsedFraction"`
	ReserveBytes             *int64  `yaml:"reserveBytes"`
	CheckIntervalSeconds     int     `yaml:"checkIntervalSeconds"`
}

// MemorySettings divides the memory.
type MemorySettings struct {
	LimitBytes                  int64   `yaml:"limitBytes"`
	GoMemoryLimitFraction       float64 `yaml:"goMemoryLimitFraction"`
	PebbleCacheBytes            int64   `yaml:"pebbleCacheBytes"`
	PebbleMemTableBytes         int64   `yaml:"pebbleMemTableBytes"`
	PebbleL0StopWritesThreshold int     `yaml:"pebbleL0StopWritesThreshold"`
}

// ConsoleSettings turns the web console on.
type ConsoleSettings struct {
	Enabled bool `yaml:"enabled"`
}

// YAML returns the settings as the configuration file of a server.
func (s *Settings) YAML() ([]byte, error) {
	// A block that the server hands on can be a string that holds JSON.
	return yaml.Marshal(struct {
		Settings           `yaml:",inline"`
		PersistenceConfig  string `yaml:"persistenceConfig,omitempty"`
		ProducerAuthConfig string `yaml:"producerAuthConfig,omitempty"`
		WorkerAuthConfig   string `yaml:"workerAuthConfig,omitempty"`
	}{*s, string(s.PersistenceConfig), string(s.ProducerAuthConfig), string(s.WorkerAuthConfig)})
}

// Persist changes one key of PersistenceConfig.
func (s *Settings) Persist(key string, value any) {
	block := map[string]any{}
	_ = json.Unmarshal(s.PersistenceConfig, &block)
	block[key] = value
	s.PersistenceConfig, _ = json.Marshal(block)
}
