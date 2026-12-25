package server

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

func TestDevelopmentShortcutWarnsOnceWhenOn(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// Off, whatever the environment is called: nothing to announce.
	for _, env := range []string{"dev", "prod", ""} {
		warnDevelopmentShortcuts(logger, &config.Config{Env: env})
	}
	if out.Len() != 0 {
		t.Fatalf("a warning was logged with the shortcut off: %s", out.String())
	}

	warnDevelopmentShortcuts(logger, &config.Config{Env: "prod", DevAllowRoleHeader: true})
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("%d log lines, want one warning: %s", len(lines), out.String())
	}
	for _, want := range []string{`"level":"WARN"`, `"setting":"devAllowRoleHeader"`, `"event":"codeq_dev_shortcut_enabled"`, "X-Role"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("warning %s does not contain %s", lines[0], want)
		}
	}
}
