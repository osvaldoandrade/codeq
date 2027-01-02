//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"math"
	"strconv"
	"strings"
)

func none() map[string]string { return map[string]string{} }

// variables are those of the server, by the values that are worth a try with them.
func variables() (numbers, truths, texts, blocks []string) {
	numbers = strings.Fields(`PORT DEFAULT_LEASE_SECONDS MAX_ATTEMPTS_DEFAULT MAX_DEFERRALS_DEFAULT ABSOLUTE_EXPIRY_MAX_IDENTITIES_PER_SHARD REQUEUE_INSPECT_LIMIT BACKOFF_BASE_SECONDS BACKOFF_MAX_SECONDS AUDIT_RETENTION_SECONDS
		LIMITS_MAX_BODY_BYTES LIMITS_MAX_CLAIM_BATCH LIMITS_MAX_CREATE_BATCH LIMITS_MAX_DELAY_SECONDS LIMITS_MAX_LEASE_SECONDS LIMITS_MAX_QUEUED_PER_QUEUE LIMITS_MAX_READY_PER_STREAM LIMITS_MAX_RESULT_BATCH LIMITS_MAX_SCHEDULES_PER_TENANT LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC LIMITS_MAX_TOPICS_PER_TENANT LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS LIMITS_TENANT_MAX_IN_FLIGHT
		MEMORY_LIMIT_BYTES PEBBLE_CACHE_BYTES PEBBLE_MEMTABLE_BYTES PEBBLE_L0_STOP_WRITES_THRESHOLD GO_MEMORY_LIMIT_FRACTION METRICS_MAX_SERIES METRICS_SAMPLE_INTERVAL_SECONDS SHUTDOWN_GRACE_PERIOD_SECONDS STORAGE_ADMISSION_MAX_USED_FRACTION STORAGE_CHECK_INTERVAL_SECONDS STORAGE_RESERVE_BYTES TRACING_SAMPLE_RATIO
		RAFT_APPLY_TIMEOUT_SECONDS RAFT_COMMIT_MS RAFT_ELECTION_MS RAFT_HEARTBEAT_MS RAFT_LEADER_LEASE_MS RAFT_SNAPSHOT_RETAIN RAFT_TRAILING_LOGS RATE_LIMIT_ADMIN_BURST_SIZE RATE_LIMIT_ADMIN_REQUESTS_PER_MINUTE RATE_LIMIT_PRODUCER_BURST_SIZE RATE_LIMIT_PRODUCER_REQUESTS_PER_MINUTE RATE_LIMIT_WEBHOOK_BURST_SIZE RATE_LIMIT_WEBHOOK_REQUESTS_PER_MINUTE RATE_LIMIT_WORKER_BURST_SIZE RATE_LIMIT_WORKER_REQUESTS_PER_MINUTE
		RESULT_WEBHOOK_BASE_BACKOFF_SECONDS RESULT_WEBHOOK_MAX_ATTEMPTS RESULT_WEBHOOK_MAX_BACKOFF_SECONDS RESULT_WEBHOOK_WINDOW_SECONDS`)
	truths = strings.Fields(`ACCESS_LOG CONSOLE_ENABLED DEV_ALLOW_ROLE_HEADER METRICS_TENANT_LABEL OTEL_EXPORTER_OTLP_INSECURE TRACING_OTLP_INSECURE TRACING_ENABLED RAFT_ALLOW_INSECURE RAFT_BOOTSTRAP RAFT_ENABLED RAFT_KEEP_LEADERS_TOGETHER RAFT_MUX_ENABLED TLS_RAFT_DIAL_TLS WEBHOOKS_DENY_PRIVATE_NETWORKS`)
	texts = strings.Fields(`BACKOFF_POLICY BIND_ADDR CODEQ_ENV IDENTITY_AUDIENCE IDENTITY_ISSUER IDENTITY_JWKS_URL IDENTITY_SERVICE_URL LOG_FORMAT LOG_LEVEL OTEL_EXPORTER_OTLP_ENDPOINT OTEL_SERVICE_NAME TRACING_OTLP_ENDPOINT TRACING_SERVICE_NAME PERSISTENCE_PROVIDER PRODUCER_AUTH_PROVIDER WORKER_AUTH_PROVIDER PRODUCER_STREAM_ADDR PRODUCER_STREAM_ADVERTISE_ADDR WORKER_STREAM_ADDR WORKER_STREAM_ADVERTISE_ADDR
		RAFT_BIND_ADDR RAFT_JOIN RAFT_PEERS RAFT_PEER_DIAL_ADDRS RAFT_PEER_HTTP_ADDRS RAFT_PEER_HTTP_CA_FILE RAFT_SELF_ID TLS_RAFT_MODE TOPIC_CONTROLLER_AUTHORITY_URL WEBHOOKS_ALLOWED_HOSTS WEBHOOKS_ALLOWED_SCHEMES WEBHOOK_HMAC_SECRET WORKER_AUDIENCE WORKER_ISSUER WORKER_JWKS_URL`)
	blocks = strings.Fields(`PERSISTENCE_CONFIG PRODUCER_AUTH_CONFIG WORKER_AUTH_CONFIG TLS_DEFAULT TLS_HTTP TLS_PRODUCER_STREAM TLS_RAFT TLS_WORKER_STREAM`)
	return numbers, truths, texts, blocks
}

func configCases() []question {
	questions := []question{ask("config.defaults")}
	try := func(names []string, values ...string) {
		for _, name := range names {
			for _, value := range values {
				questions = append(questions, ask("config.check", "", map[string]string{name: value}))
			}
		}
	}
	numbers, truths, texts, blocks := variables()
	try(numbers, "7", "-1", "0", "x")
	try(numbers[:3], " 7 ", "", "+7", "07", "0x7", "1e3", "1_000", "7.0", "65535", "65536", "9223372036854775807", "9223372036854775808")
	try([]string{"GO_MEMORY_LIMIT_FRACTION", "TRACING_SAMPLE_RATIO"}, "0.5", "1", "1.1", "NaN", "Inf", "1e-3", ".5", "0x1p-1")
	try(truths, "true", "x")
	try(truths[:2], "1", "0", "false", "TRUE", "True", "t", "yes", "on", " true ", "", "tRUE")
	try(texts, "x", "http://a.example:80", "a=b,c=d", ":9000")
	try([]string{"LOG_LEVEL", "LOG_FORMAT", "CODEQ_ENV", "BACKOFF_POLICY", "TLS_RAFT_MODE"}, "debug", "WARN", " error ", "text", "JSON", "prod", "PROD", "dev", "linear", "exp_equal_jitter", "mtls", "tls", "off")
	try([]string{"RAFT_PEERS", "RAFT_JOIN", "WEBHOOKS_ALLOWED_HOSTS"}, "a=h:1,b=h:2", "a=h:1, b=h:2 ,", "a=h:1,a=h:2", "a", "=h:1", "a=", ",", "a=h:1;b=h:2", "h:1,h:2", "a=b=c")
	try(blocks, "{}", "x", `{"path":"/data","numShards":4}`, `{"certFile":"c","keyFile":"k"}`, `{"Path":"/data"}`, "null", "[]", `{"path":"/data"}x`)
	return concat(questions, fileCases(), combinedCases())
}

// fileCases are about the file alone.
func fileCases() []question {
	files := []string{
		"port: 9000", "port: '9000'", "port: nine", "port: 9000\nport: 9001", "Port: 9000", "port:", "port: null", "port: ~", "port: 0x10", "port: 1_000", "port: 9e3", "port: 9000.0", "port: [1]", "port: 010", "port: 0o10",
		"# only a comment", "{}", "[]", "x", "a: [", "\t", "---\nport: 9000\n", "---\nport: 9000\n---\nport: 9001\n", "---\n---\n", "port: 9000\n...\n", "\ufeffport: 9000", "port: 9000\r\n", "{port: 9000, logLevel: debug}", "\xff", "port: 9000 # why", "a\x00: 1",
		"accessLog: yes", "accessLog: on", "accessLog: 'true'", "accessLog: True", "accessLog: y", "accessLog: 1", "logLevel: DEBUG", "logLevel: no", "logLevel: 5", "timezone: Nowhere", "timezone: UTC", "env: prod", "unknown: 1", "raft:\n  selfID: a", "raft: 5", "raft: null", "raft: {}", "raft:\n  peers: [a]", "raft:\n  peers:\n    a: 5", "raft:\n  join: a",
		"limits:\n  maxBodyBytes: 1073741825", "limits:\n  maxDelaySeconds: -1", "limits:\n  maxSubscriptionsPerTopic: 0", "limits: &l\n  maxCreateBatch: 5\naudit: *l", "base: &b\n  maxCreateBatch: 5\nlimits:\n  <<: *b", "limits:\n  <<: {maxCreateBatch: 5}", "webhooks:\n  denyPrivateNetworks: false\n  allowedHosts: [a.example, '*.b.example', 10.0.0.0/8]", "webhooks:\n  allowedHosts: ['a b']", "webhooks:\n  allowedSchemes: [ftp]", "webhooks:\n  allowedSchemes: []",
		"rateLimit:\n  producer:\n    requestsPerMinute: 60", "rateLimit:\n  producer:\n    requestsPerMinute: 60\n    burstSize: 5", "rateLimit:\n  producer:\n    burstSize: 5", "rateLimit:\n  other:\n    burstSize: 5",
		"persistenceConfig:\n  path: /data\n  numShards: 4\n  fsyncOnCommit: true", "persistenceConfig: '{\"path\":\"/data\"}'", "persistenceConfig:\n  path: 5", "persistenceConfig:\n  other: 5", "persistenceConfig:\n  numShards: 0", "persistenceConfig:\n  numShards: -1", "persistenceConfig:\n  numShards: 1000", "persistenceConfig: []", "persistenceConfig:\n  syncIntervalMs: -1",
		"producerAuthProvider: static\nproducerAuthConfig:\n  token: dev\n  raw:\n    tid: acme", "producerAuthConfig: \"dev\"", "workerAuthProvider: jwks", "workerAuthProvider: nobody", "tls:\n  http:\n    certFile: a.pem", "tls:\n  http:\n    certFile: a.pem\n    keyFile: b.pem\n    minVersion: '1.3'", "tls:\n  http:\n    certFile: a.pem\n    keyFile: b.pem\n    minVersion: '1.1'", "tls:\n  default:\n    certFile: a.pem\n    keyFile: b.pem\n    clientAuth: require", "tls:\n  raft:\n    mode: on",
		"shutdown:\n  gracePeriodSeconds: 0", "metrics:\n  maxSeries: -1", "memory:\n  goMemoryLimitFraction: 1.5", "storage:\n  admissionMaxUsedFraction: 2", "bindAddr: 127.0.0.1", "bindAddr: '[::1]'", "bindAddr: 'a b'", "workerStreamAddr: :9100\nproducerStreamAddr: :9100", "workerStreamAddr: :8080", "workerStreamAddr: 9100", "workerStreamAddr: :9100\nworkerStreamAdvertiseAddr: codeq-0:9100", "workerStreamAdvertiseAddr: 0.0.0.0:9100",
	}
	questions := make([]question, 0, len(files))
	for _, file := range files {
		questions = append(questions, ask("config.check", file, none()))
	}
	return questions
}

// combinedCases are settings that only make sense together, and the order of a file, a
// variable and a default.
func combinedCases() []question {
	raft := func(more string) string {
		return "raft:\n  enabled: true\n  selfId: a\n  bindAddr: 127.0.0.1:7000\n" + more
	}
	const peers = "  peers:\n    a: 127.0.0.1:7000\n    b: 127.0.0.1:7001\n    c: 127.0.0.1:7002\n"
	files := []string{
		raft(""), raft(peers), raft(peers + "  bootstrap: true\n"), raft(strings.Replace(peers, "a: ", "z: ", 1)), raft(strings.Replace(peers, "7001", "7000", 1)), raft(strings.Replace(peers, "127.0.0.1:7001", "0.0.0.0:7001", 1)), raft(strings.Replace(peers, "127.0.0.1:7001", "b.example:7001", 1)), raft(strings.Replace(peers, "127.0.0.1:7001", "b.example", 1)), raft(strings.Replace(peers, "127.0.0.1:7001", "b.example:7001", 1) + "  allowInsecure: true\n"),
		raft("  join: [127.0.0.1:7001]\n"), raft("  join: [b:7001]\n" + peers), raft("  join: [b:7001]\n  bootstrap: true\n"), raft(peers + "  peerHTTPAddrs:\n    b: http://127.0.0.1:8081\n"), raft(peers + "  peerHTTPAddrs:\n    b: 127.0.0.1:8081\n"), raft(peers + "  peerHTTPAddrs:\n    d: http://127.0.0.1:8081\n"), raft(peers + "  peerDialAddrs:\n    b: 127.0.0.1:7101\n"), raft(peers + "  peerDialAddrs:\n    d: 127.0.0.1:7101\n"),
		raft(peers + "  heartbeatMS: 500\n  electionMS: 200\n"), raft(peers + "  heartbeatMS: 500\n  electionMS: 1000\n  leaderLeaseMS: 700\n"), raft(peers + "  trailingLogs: 1\n"), raft(peers + "  snapshotRetain: -1\n"), raft(peers + "  muxEnabled: true\npersistenceConfig:\n  numShards: 3\n"), raft(peers + "persistenceConfig:\n  numShards: 3\n"), raft(peers + "persistenceProvider: memory\n"),
		raft(peers + "tls:\n  raft:\n    mode: mtls\n    certFile: a\n    keyFile: b\n"), raft(peers + "tls:\n  raft:\n    mode: mtls\n    certFile: a\n    keyFile: b\n    clientCAFile: c\n"), "env: prod", "env: prod\nidentityJwksUrl: https://x/jwks\nidentityIssuer: i\nidentityAudience: a\nworkerJwksUrl: https://x/jwks\nworkerIssuer: i\n", "env: prod\nproducerAuthProvider: static\nworkerAuthProvider: static\n", "env: prod\ndevAllowRoleHeader: true\n", "identityJwksUrl: ftp://x", "backoffBaseSeconds: 100\nbackoffMaxSeconds: 10\n", "resultWebhookBaseBackoffSeconds: 100\nresultWebhookMaxBackoffSeconds: 10\n", "producerAuthProvider: jwks\n", "consoleEnabled: true\n", "console:\n  enabled: true\n",
	}
	var questions []question
	for _, file := range files {
		questions = append(questions, ask("config.check", file, none()))
	}
	for _, variables := range []map[string]string{{"PORT": "9100"}, {"PORT": ""}, {"PORT": "x"}, {"PORT": "9100", "LOG_LEVEL": "warn", "UNKNOWN_VARIABLE": "x"}, {"TRACING_SERVICE_NAME": "a", "OTEL_SERVICE_NAME": "b"}, {"OTEL_SERVICE_NAME": "b"}, {"TLS_DEFAULT": `{"certFile":"c","keyFile":"k"}`, "TLS_HTTP": `{"clientAuth":"require"}`}} {
		questions = append(questions, ask("config.check", "port: 9000\nlogLevel: debug\ntracingServiceName: c\n", variables), ask("config.check", "a: [", variables))
	}
	return questions
}

func memoryCases() []question {
	const mib = 1 << 20
	questions := each("memory.limit", "max", " max\n", "Max", "", "0", "1", "-1", "+1", " 1073741824\n", "1e9", "4611686018427387903", "4611686018427387904", "9223372036854771712", "9223372036854775807", "18446744073709551615", "18446744073709551616", "1_000", "x", "1 2")
	for _, limit := range []int64{-1, 0, 1, 64 * mib, 128 * mib, 256 * mib, 300 * mib, 512 * mib, 1000 * mib, 1 << 30, 3 << 30, 8 << 30, 64 << 30, 1_000_000_007, 1<<53 + 1, 1<<62 - 1} {
		for _, shards := range []int{0, 1, 3, 16, 300} {
			questions = append(questions, ask("memory.plan", limit, shards, 0, 0))
		}
		questions = append(questions, ask("memory.plan", limit, 3, 5*mib, 0), ask("memory.plan", limit, 3, 0, 7*mib), ask("memory.plan", limit, 3, -1, int64(math.MaxInt64)))
		for _, fraction := range []float64{0.7, 0, 1, 0.1, 1.5, -1} {
			questions = append(questions, ask("memory.go_limit", limit, fraction))
		}
	}
	v2, v1 := "0::/pod/app\n", "12:memory:/docker/x\n11:cpu,cpuacct:/docker/x\n"
	for _, own := range []string{"", v2, v1, v1 + v2, "0::/\n", "0::/../..\n", "x\n", "0::\n", "5:cpu,memory:/both\n"} {
		for _, files := range []map[string]string{{}, {"memory.max": "1000\n"}, {"memory.max": "max", "pod/app/memory.max": "2000"}, {"memory.max": "1000", "pod/app/memory.max": "max"}, {"memory/memory.limit_in_bytes": "3000"}, {"memory/memory.limit_in_bytes": "3000", "memory/docker/x/memory.limit_in_bytes": "9223372036854771712"}, {"memory.max": "x"}, {"memory/both/memory.limit_in_bytes": "5000"}, {"memory.max": "1000", "memory/memory.limit_in_bytes": "3000"}} {
			questions = append(questions, ask("memory.resolve", 0, own, files))
		}
	}
	return append(questions, ask("memory.resolve", 500, v2, map[string]string{"memory.max": "1000"}), ask("memory.resolve", -5, v2, map[string]string{"memory.max": "1000"}), ask("memory.resolve", 0, v2, map[string]string{"memory.max": strconv.FormatUint(math.MaxUint64, 10)}))
}
