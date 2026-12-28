package config

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGracePeriod(t *testing.T) {
	path := writeConfig(t, "shutdown:\n  gracePeriodSeconds: 45\n")
	load := func(path string) time.Duration {
		t.Helper()
		cfg, err := LoadConfigOptional(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("a valid grace period was refused: %v", err)
		}
		return cfg.Shutdown.GracePeriod()
	}
	if got := load(""); got != 30*time.Second {
		t.Errorf("default = %s, want 30s", got)
	}
	if got := (ShutdownConfig{}).GracePeriod(); got != 30*time.Second {
		t.Errorf("a Config built in code has a grace period of %s, want 30s", got)
	}
	if got := load(path); got != 45*time.Second {
		t.Errorf("the file says 45, the grace period is %s", got)
	}
	t.Setenv("SHUTDOWN_GRACE_PERIOD_SECONDS", "60")
	if got := load(path); got != time.Minute {
		t.Errorf("the variable says 60, the grace period is %s", got)
	}
	t.Setenv("SHUTDOWN_GRACE_PERIOD_SECONDS", "0")
	if got := load(path); got != 30*time.Second {
		t.Errorf("zero gave %s, want the default", got)
	}
}

func TestGracePeriodIsDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/cluster-operations.md")
	if err != nil {
		t.Fatal(err)
	}
	row := fmt.Sprintf("| `shutdown.gracePeriodSeconds` | `SHUTDOWN_GRACE_PERIOD_SECONDS` | `%d` |", DefaultGracePeriodSeconds)
	if !strings.Contains(string(doc), row) {
		t.Errorf("docs/cluster-operations.md does not have the row %s", row)
	}
}

func TestGracePeriodOutOfRangeStopsTheStart(t *testing.T) {
	for _, seconds := range []int{-1, 3601} {
		cfg, err := LoadConfigOptional("")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Shutdown.GracePeriodSeconds = seconds
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "shutdown.gracePeriodSeconds must be within [1, 3600]") {
			t.Errorf("%d: Validate = %v", seconds, err)
		}
	}
}
