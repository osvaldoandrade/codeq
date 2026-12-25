package config

import (
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
)

func TestAuditRetention(t *testing.T) {
	const ninetyDays = 7776000
	path := writeConfig(t, "audit:\n  retentionSeconds: 86400\n")
	load := func(path string) int {
		t.Helper()
		cfg, err := LoadConfigOptional(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("a valid retention was refused: %v", err)
		}
		return cfg.Audit.RetentionSeconds
	}
	if got := load(""); got != ninetyDays {
		t.Errorf("default = %d, want %d", got, ninetyDays)
	}
	if got := (AuditConfig{}).OrDefaults().RetentionSeconds; got != ninetyDays {
		t.Errorf("a Config built in code keeps records for %d s, want %d", got, ninetyDays)
	}
	if got := load(path); got != 86400 {
		t.Errorf("the file says 86400, the setting is %d", got)
	}
	t.Setenv("AUDIT_RETENTION_SECONDS", "3600")
	if got := load(path); got != 3600 {
		t.Errorf("the variable says 3600, the setting is %d", got)
	}
	t.Setenv("AUDIT_RETENTION_SECONDS", "0")
	if got := load(path); got != ninetyDays {
		t.Errorf("zero gave %d, want the default", got)
	}
}

func TestAuditRetentionIsDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/audit.md")
	if err != nil {
		t.Fatal(err)
	}
	row := fmt.Sprintf("| `audit.retentionSeconds` | `AUDIT_RETENTION_SECONDS` | `%d`, 90 days |", DefaultAuditRetentionSeconds)
	if !strings.Contains(string(doc), row) {
		t.Errorf("docs/audit.md does not have the row %s", row)
	}
}

func TestAuditRetentionOutOfRangeStopsTheStart(t *testing.T) {
	for _, seconds := range []int{-1, math.MaxInt32 + 1} {
		cfg, err := LoadConfigOptional("")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Audit.RetentionSeconds = seconds
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "audit.retentionSeconds must be within [1, 2147483647]") {
			t.Errorf("%d: Validate = %v", seconds, err)
		}
	}
}
