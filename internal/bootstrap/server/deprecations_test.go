package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

const (
	deprecationHelperEnv = "CODEQ_TEST_DEPRECATION_HELPER"
	deprecationDoneLog   = "DEPRECATION_HELPER_DONE"
	// levelOfWarnings is the logLevel of a server that logs its warnings. The
	// other servers of these tests log errors only.
	levelOfWarnings = "warn"
)

// deprecationWarning is a log line about something deprecated.
type deprecationWarning struct{ Level, Msg, Event, Setting, TenantID string }

// loggedByChild runs the calling test again in a child process, with helper in
// its environment, and returns what it logged with event. A server logs to the
// standard output of its process, so no test can read that in its own. The child
// prints deprecationDoneLog when it has done its part.
func loggedByChild(t *testing.T, helper, event string) []deprecationWarning {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, exe, "-test.run=^"+t.Name()+"$")
	command.Env = append(os.Environ(), deprecationHelperEnv+"="+helper)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	stdout, err := command.Output()
	if err != nil || !bytes.Contains(stdout, []byte(deprecationDoneLog)) {
		t.Fatalf("helper %s: %v\nstdout:\n%s\nstderr:\n%s", helper, err, stdout, stderr.String())
	}
	var warnings []deprecationWarning
	for _, line := range strings.Split(string(stdout), "\n") {
		var entry deprecationWarning
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Event == event {
			warnings = append(warnings, entry)
		}
	}
	return warnings
}

// TestStartWarnsOnceAboutADeprecatedSetting starts the application in a child
// process, because it logs to the standard output of the process. The setting is
// gone, but a configuration that has it off changes nothing, so the server
// starts, and its log names the setting in one warning. Without the setting
// there is none.
func TestStartWarnsOnceAboutADeprecatedSetting(t *testing.T) {
	t.Parallel()
	if helper := os.Getenv(deprecationHelperEnv); helper != "" {
		startWithProducerAsWorker(t, helper)
		return
	}
	const event = "codeq_deprecated_setting"
	if warnings := loggedByChild(t, "null", event); len(warnings) != 0 {
		t.Errorf("a server without the setting warns about it: %+v", warnings)
	}
	warnings := loggedByChild(t, "false", event)
	if len(warnings) != 1 || warnings[0].Level != "WARN" || warnings[0].Setting != "allowProducerAsWorker" ||
		!strings.HasPrefix(warnings[0].Msg, `configuration key "allowProducerAsWorker" was removed in v0.7.0: `) {
		t.Errorf("warnings %+v, want one about allowProducerAsWorker", warnings)
	}
}

// TestTheStartNamesTheSubscriptionSettings: v0.9.0 does not start with a setting
// of the worker subscriptions, so the log of a start names each one that the
// configuration has, in the file or as a variable.
func TestTheStartNamesTheSubscriptionSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codeq.yml")
	if err := os.WriteFile(path, []byte("subscriptionCleanupIntervalSeconds: 300\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUBSCRIPTION_MIN_INTERVAL_SECONDS", "7")
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	warnAboutSettings(slog.New(slog.NewJSONHandler(&log, nil)), cfg)

	var logged []string
	for entries := json.NewDecoder(&log); entries.More(); {
		var line deprecationWarning
		if err := entries.Decode(&line); err != nil {
			t.Fatal(err)
		}
		if line.Level != "WARN" || line.Event != "codeq_deprecated_setting" || !strings.Contains(line.Msg, "v0.9.0 refuses to start with it") {
			t.Errorf("logged %+v, want a warning about what v0.9.0 does", line)
		}
		logged = append(logged, line.Setting)
	}
	if want := []string{"subscriptionMinIntervalSeconds", "subscriptionCleanupIntervalSeconds"}; !slices.Equal(logged, want) {
		t.Errorf("the log names %q, want %q", logged, want)
	}
}

// startWithProducerAsWorker is the child process of the first test. It loads
// its configuration from a file, because only the loader knows the setting.
func startWithProducerAsWorker(t *testing.T, value string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "codeq.yml")
	file := fmt.Sprintf(`
logLevel: %s
localArtifactsDir: %s
persistenceConfig: {path: %s}
producerAuthProvider: static
producerAuthConfig: {token: producer}
workerAuthProvider: static
workerAuthConfig: {token: worker}
allowProducerAsWorker: %s
`, levelOfWarnings, dir, filepath.Join(dir, "pebble"), value)
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	fmt.Println(deprecationDoneLog)
	_ = app.TracingShutdown(context.Background())
}

// A rate limit without one of its numbers limits nothing, and the log says so
// when the server starts.
func TestStartWarnsAboutARateLimitThatLimitsNothing(t *testing.T) {
	var log bytes.Buffer
	cfg := &config.Config{}
	cfg.RateLimit.Producer = config.RateLimitBucketConfig{RequestsPerMinute: 600, BurstSize: 10}
	cfg.RateLimit.Worker.RequestsPerMinute = 600
	warnAboutSettings(slog.New(slog.NewJSONHandler(&log, nil)), cfg)
	var warning deprecationWarning
	if err := json.Unmarshal(log.Bytes(), &warning); err != nil {
		t.Fatalf("the log is not one warning: %v\n%s", err, log.String())
	}
	if warning.Level != "WARN" || warning.Event != "codeq_rate_limit_incomplete" || warning.Setting != "rateLimit.worker" {
		t.Errorf("warning %+v, want one about rateLimit.worker", warning)
	}
}
