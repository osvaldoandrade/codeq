package config

import (
	"testing"
)

// TestDevAllowRoleHeaderIsOffUnlessSet: the shortcut never follows from a
// default. The environment defaults to "dev" and naming it changes nothing.
func TestDevAllowRoleHeaderIsOffUnlessSet(t *testing.T) {
	for name, body := range map[string]string{
		"empty file":       "",
		"env dev":          "env: dev\n",
		"env prod":         "env: prod\n",
		"setting set off":  "env: dev\ndevAllowRoleHeader: false\n",
		"unrelated values": "port: 8081\nlogLevel: debug\n",
	} {
		cfg, err := LoadConfig(writeConfig(t, body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.DevAllowRoleHeader {
			t.Errorf("%s: devAllowRoleHeader is on", name)
		}
	}
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Env != "dev" || cfg.DevAllowRoleHeader {
		t.Fatalf("without a file: env %q, devAllowRoleHeader %v; want the dev default and the shortcut off", cfg.Env, cfg.DevAllowRoleHeader)
	}
}

func TestDevAllowRoleHeaderFromFileAndEnvironment(t *testing.T) {
	on := writeConfig(t, "env: prod\ndevAllowRoleHeader: true\n")
	off := writeConfig(t, "env: dev\n")

	cfg, err := LoadConfig(on)
	if err != nil || !cfg.DevAllowRoleHeader {
		t.Fatalf("file sets it on: %v, %v", cfg, err)
	}
	for value, want := range map[string]bool{"true": true, "TRUE": true, "1": true, "yes": true, "false": false, "0": false, "no": false} {
		t.Setenv("DEV_ALLOW_ROLE_HEADER", value)
		for name, path := range map[string]string{"file on": on, "file off": off} {
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DevAllowRoleHeader != want {
				t.Errorf("DEV_ALLOW_ROLE_HEADER=%s with %s: %v, want %v (the environment overrides the file)", value, name, cfg.DevAllowRoleHeader, want)
			}
		}
	}
}

// A value that is neither does not decide who gets access: it stops the start.
func TestDevAllowRoleHeaderRefusesAnythingElse(t *testing.T) {
	t.Setenv("DEV_ALLOW_ROLE_HEADER", "enabled")
	_, err := LoadConfigOptional("")
	if invalid := errorsOf[*EnvError](err); len(invalid) != 1 || invalid[0].Name != "DEV_ALLOW_ROLE_HEADER" {
		t.Errorf("error = %v, want one for DEV_ALLOW_ROLE_HEADER", err)
	}
}
