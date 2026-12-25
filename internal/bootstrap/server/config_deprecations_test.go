package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

const (
	deprecationHelperEnv     = "CODEQ_TEST_DEPRECATION_HELPER"
	deprecationHelperPathEnv = "CODEQ_TEST_DEPRECATION_PATH"
	deprecationStartedMarker = "DEPRECATED_CLUSTER_NODE_STARTED"
)

// logLine is what the tests read of one line of the server's JSON log.
type logLine struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

// readLog returns the JSON log lines of out and skips anything else a test
// binary prints next to them.
func readLog(t *testing.T, out []byte) []logLine {
	t.Helper()
	var lines []logLine
	scanner := bufio.NewScanner(bytes.NewReader(out))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		var line logLine
		if json.Unmarshal(scanner.Bytes(), &line) == nil && line.Level != "" {
			lines = append(lines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read log: %v", err)
	}
	return lines
}

// deprecationWarnings returns the warnings that name the release removing a
// configuration key.
func deprecationWarnings(lines []logLine) []string {
	var warnings []string
	for _, line := range lines {
		if line.Level == slog.LevelWarn.String() && strings.Contains(line.Msg, "v0.6.0") {
			warnings = append(warnings, line.Msg)
		}
	}
	return warnings
}

func TestWarnDeprecatedConfigLogsOneWarningPerKeyGroup(t *testing.T) {
	var logs bytes.Buffer
	rt := &pebbleRuntime{
		cfg: &config.Config{
			RedisAddr:     "localhost:6379",
			RedisPassword: "secret",
			Cluster:       config.ClusterConfig{Enabled: true},
			Sharding:      config.ShardingConfig{Enabled: true},
		},
		logger: slog.New(slog.NewJSONHandler(&logs, nil)),
	}
	rt.warnDeprecatedConfig()

	lines := readLog(t, logs.Bytes())
	warnings := deprecationWarnings(lines)
	groups := []string{"cluster.*", "sharding.*", "redisAddr", "redisPassword"}
	if len(lines) != len(groups) || len(warnings) != len(groups) {
		t.Fatalf("want %d lines, all of them warnings that name v0.6.0, got:\n%s", len(groups), logs.String())
	}
	for i, group := range groups {
		if !strings.HasPrefix(warnings[i], group+" ") || !strings.Contains(warnings[i], "UPGRADING.md") {
			t.Errorf("warning %d: want the one for %s, pointing to UPGRADING.md, got %s", i, group, warnings[i])
		}
	}

	logs.Reset()
	rt.cfg = &config.Config{Raft: config.RaftConfig{Enabled: true, SelfID: topicNodeOne}}
	rt.warnDeprecatedConfig()
	if logs.Len() != 0 {
		t.Fatalf("a configuration with no deprecated key logged:\n%s", logs.String())
	}
}

// TestStartWithClusterEnabledWarnsOnce starts the application in a child
// process, because the bootstrap logs to the standard output of the process.
// The server still starts with cluster.enabled, and its log has exactly one
// warning that names the release removing the mode.
func TestStartWithClusterEnabledWarnsOnce(t *testing.T) {
	if os.Getenv(deprecationHelperEnv) == "1" {
		startDeprecatedClusterNode(t)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, exe, "-test.run=^TestStartWithClusterEnabledWarnsOnce$")
	command.Env = append(os.Environ(), deprecationHelperEnv+"=1", deprecationHelperPathEnv+"="+t.TempDir())
	var stderr bytes.Buffer
	command.Stderr = &stderr
	stdout, err := command.Output()
	if err != nil || !bytes.Contains(stdout, []byte(deprecationStartedMarker)) {
		t.Fatalf("server did not start with cluster.enabled: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr.String())
	}

	warnings := deprecationWarnings(readLog(t, stdout))
	if len(warnings) != 1 {
		t.Fatalf("want one warning that names v0.6.0, got %d: %q\nstdout:\n%s", len(warnings), warnings, stdout)
	}
	for _, want := range []string{"cluster.*", "v0.6.0", "UPGRADING.md"} {
		if !strings.Contains(warnings[0], want) {
			t.Errorf("warning does not mention %q: %s", want, warnings[0])
		}
	}
}

// startDeprecatedClusterNode is the child of TestStartWithClusterEnabledWarnsOnce:
// it validates and starts a one-node static-ring cluster the way cmd/server does.
func startDeprecatedClusterNode(t *testing.T) {
	t.Helper()
	cfg := newTopicPebbleConfig(t, os.Getenv(deprecationHelperPathEnv))
	cfg.RedisAddr = ""
	const self = "node-a"
	// Port 0 lets the kernel choose the cluster listener, so nothing collides.
	const grpcAddr = "127.0.0.1:0"
	cfg.Cluster = config.ClusterConfig{
		Enabled:  true,
		SelfID:   self,
		GRPCAddr: grpcAddr,
		Nodes:    []config.ClusterNodeSpec{{ID: self, GRPCAddr: grpcAddr}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if _, err := NewApplication(cfg); err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	fmt.Println(deprecationStartedMarker)
}
