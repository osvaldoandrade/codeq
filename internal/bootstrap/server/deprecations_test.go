package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const (
	deprecationHelperEnv  = "CODEQ_TEST_DEPRECATION_HELPER"
	deprecationStartedLog = "DEPRECATED_SETTING_NODE_STARTED"
)

// TestStartWarnsOnceAboutADeprecatedSetting starts the application in a child
// process, because it logs to the standard output of the process. A deprecated
// setting still works, so the server starts, and its log names the setting in
// one warning. Without the setting there is none.
func TestStartWarnsOnceAboutADeprecatedSetting(t *testing.T) {
	if helper := os.Getenv(deprecationHelperEnv); helper != "" {
		startWithProducerAsWorker(t, helper == "true")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"true", "false"} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		command := exec.CommandContext(ctx, exe, "-test.run=^TestStartWarnsOnceAboutADeprecatedSetting$")
		command.Env = append(os.Environ(), deprecationHelperEnv+"="+setting)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		stdout, err := command.Output()
		if err != nil || !bytes.Contains(stdout, []byte(deprecationStartedLog)) {
			t.Fatalf("allowProducerAsWorker=%s: the server did not start: %v\nstdout:\n%s\nstderr:\n%s", setting, err, stdout, stderr.String())
		}

		var warnings []string
		for _, line := range strings.Split(string(stdout), "\n") {
			var entry struct{ Level, Msg, Event, Setting string }
			if json.Unmarshal([]byte(line), &entry) == nil && entry.Event == "codeq_deprecated_setting" {
				warnings = append(warnings, entry.Level+" "+entry.Setting+": "+entry.Msg)
			}
		}
		switch {
		case setting == "false":
			if len(warnings) != 0 {
				t.Errorf("a server without the setting warns about it: %q", warnings)
			}
		case len(warnings) != 1 || !strings.HasPrefix(warnings[0], "WARN allowProducerAsWorker: allowProducerAsWorker is deprecated: v0.7.0 removes it."):
			t.Errorf("warnings %q, want one about allowProducerAsWorker\nstdout:\n%s", warnings, stdout)
		}
	}
}

// startWithProducerAsWorker is the child process of the test above.
func startWithProducerAsWorker(t *testing.T, allow bool) {
	t.Helper()
	cfg := newTopicPebbleConfig(t, t.TempDir()+"/pebble")
	cfg.AllowProducerAsWorker = allow
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	fmt.Println(deprecationStartedLog)
	_ = app.TracingShutdown(context.Background())
}
