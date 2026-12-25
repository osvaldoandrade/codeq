package config

import "testing"

// The console is off unless the file or the environment turns it on, whatever
// env is, and the environment has the last word.
func TestTheConsoleIsOffUnlessSet(t *testing.T) {
	const on, off = "console:\n  enabled: true\n", "console:\n  enabled: false\n"
	for _, tc := range []struct {
		name, file, variable string
		want                 bool
	}{
		{"an empty file", "", "", false},
		{"dev", "env: dev\n", "", false},
		{"an empty group", "console: {}\n", "", false},
		{"off in the file", off, "", false},
		{"on in the file", on, "", true},
		{"on in the environment", "", "true", true},
		{"the environment over a file that says off", off, "1", true},
		{"the environment over a file that says on", on, "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleanEnvironment(t)
			t.Setenv("CONSOLE_ENABLED", tc.variable)
			cfg, err := LoadConfig(writeConfig(t, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Console.Enabled != tc.want {
				t.Errorf("enabled = %v, want %v", cfg.Console.Enabled, tc.want)
			}
		})
	}
}
