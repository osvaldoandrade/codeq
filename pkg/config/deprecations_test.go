package config

import (
	"strings"
	"testing"
)

func TestNothingIsDeprecatedByDefault(t *testing.T) {
	t.Setenv("ALLOW_PRODUCER_AS_WORKER", "")
	loaded, err := LoadConfigOptional("")
	if err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]*Config{"zero": {}, "defaults": loaded, "every other shortcut": {DevAllowRoleHeader: true}} {
		if got := cfg.Deprecations(); len(got) != 0 {
			t.Errorf("%s: %+v, want no deprecated setting", name, got)
		}
	}
}

// TestAllowProducerAsWorkerIsDeprecated: the notice reaches the operator
// however the setting was turned on, and says when it goes, what takes its
// place and where that is described.
func TestAllowProducerAsWorkerIsDeprecated(t *testing.T) {
	for _, tc := range []struct {
		name, file, env string
		used            bool
	}{
		{name: "file", file: "true", used: true},
		{name: "environment", env: "true", used: true},
		{name: "environment over the file", file: "true", env: "false"},
		{name: "off in the file", file: "false"},
		{name: "off in the environment", env: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALLOW_PRODUCER_AS_WORKER", tc.env)
			path := ""
			if tc.file != "" {
				path = writeConfig(t, "env: dev\nallowProducerAsWorker: "+tc.file+"\n")
			}
			cfg, err := LoadConfigOptional(path)
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.Deprecations()
			if cfg.AllowProducerAsWorker != tc.used || (len(got) == 1) != tc.used || len(got) > 1 {
				t.Fatalf("setting %v, deprecated settings %+v; want in use: %v", cfg.AllowProducerAsWorker, got, tc.used)
			}
			if !tc.used {
				return
			}
			if got[0].Setting != "allowProducerAsWorker" {
				t.Errorf("setting %q", got[0].Setting)
			}
			for _, want := range []string{"v0.7.0", "worker scopes", "eventTypes", "docs/security/scopes.md"} {
				if !strings.Contains(got[0].Message, want) {
					t.Errorf("message does not mention %q: %s", want, got[0].Message)
				}
			}
			if err := cfg.Validate(); err != nil {
				t.Errorf("a deprecated setting still works, and Validate refuses it: %v", err)
			}
		})
	}
}
