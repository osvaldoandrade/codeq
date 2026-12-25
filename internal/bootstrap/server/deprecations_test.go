package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	deprecationHelperEnv = "CODEQ_TEST_DEPRECATION_HELPER"
	deprecationDoneLog   = "DEPRECATION_HELPER_DONE"
	// levelOfWarnings is the logLevel of a server that logs its warnings. The
	// other servers of these tests log errors only.
	levelOfWarnings = "warn"
)

// deprecationWarning is a log line about something deprecated.
type deprecationWarning struct{ Level, Msg, Event, Setting, TenantID, WorkerID string }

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
// process, because it logs to the standard output of the process. A deprecated
// setting still works, so the server starts, and its log names the setting in
// one warning. Without the setting there is none.
func TestStartWarnsOnceAboutADeprecatedSetting(t *testing.T) {
	if helper := os.Getenv(deprecationHelperEnv); helper != "" {
		startWithProducerAsWorker(t, helper == "true")
		return
	}
	const event = "codeq_deprecated_setting"
	if warnings := loggedByChild(t, "false", event); len(warnings) != 0 {
		t.Errorf("a server without the setting warns about it: %+v", warnings)
	}
	warnings := loggedByChild(t, "true", event)
	if len(warnings) != 1 || warnings[0].Level != "WARN" || warnings[0].Setting != "allowProducerAsWorker" ||
		!strings.HasPrefix(warnings[0].Msg, "allowProducerAsWorker is deprecated: v0.7.0 removes it.") {
		t.Errorf("warnings %+v, want one about allowProducerAsWorker", warnings)
	}
}

// startWithProducerAsWorker is the child process of the test above.
func startWithProducerAsWorker(t *testing.T, allow bool) {
	t.Helper()
	cfg := newTopicPebbleConfig(t, t.TempDir()+"/pebble")
	cfg.LogLevel = levelOfWarnings
	cfg.AllowProducerAsWorker = allow
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	fmt.Println(deprecationDoneLog)
	_ = app.TracingShutdown(context.Background())
}

// TestAServerWarnsAboutClaimsWithoutCommands: the server that takes the claims
// logs one warning for each tenant that makes them, over HTTP and on the stream
// together, and none for a tenant whose claims are for named commands.
func TestAServerWarnsAboutClaimsWithoutCommands(t *testing.T) {
	const worker = "worker-without-commands"
	if os.Getenv(deprecationHelperEnv) != "" {
		s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.LogLevel = levelOfWarnings })
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		claim := func(tenant string, grant ...string) {
			for _, way := range s.claimsWithoutCommands(ctx) {
				for _, command := range []domain.Command{domain.CmdGenerateMaster, "listed"} {
					s.createTask(s.producerToken(tenant), string(command))
				}
				way.claim(s.workerToken(tenant, worker, grant...))
			}
		}
		claim(isoTenantA, "*")
		claim(isoTenantB, "listed", "*")
		claim("tenant-with-a-list", "listed")
		s.expect(s.call(http.MethodPost, pathClaim, s.workerToken("tenant-that-names", worker), map[string]any{keyCommands: []string{"listed"}}), http.StatusNoContent, "", "a claim that names a command")
		fmt.Println(deprecationDoneLog)
		return
	}
	var tenants []string
	for _, w := range loggedByChild(t, "claims", "codeq_deprecated_claim") {
		if w.Level != "WARN" || w.WorkerID != worker || !strings.Contains(w.Msg, "v0.7.0") {
			t.Errorf("warning %+v, want one about v0.7.0 that names %s", w, worker)
		}
		tenants = append(tenants, w.TenantID)
	}
	slices.Sort(tenants)
	if want := []string{isoTenantA, isoTenantB}; !slices.Equal(tenants, want) {
		t.Errorf("warnings about %q, want one about each of %q", tenants, want)
	}
}
