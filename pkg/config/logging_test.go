package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// logged writes one line per level with the logger of cfg and returns them.
func logged(cfg *Config) []string {
	var out bytes.Buffer
	logger := cfg.Logger(&out)
	logger.Debug("line", "level-is", "debug")
	logger.Info("line", "level-is", "info")
	logger.Warn("line", "level-is", "warn")
	logger.Error("line", "level-is", "error")
	return strings.Split(strings.TrimSpace(out.String()), "\n")
}

func TestLogLevelDecidesWhatIsLogged(t *testing.T) {
	all := []string{"debug", "info", "warn", "error"}
	for _, c := range []struct {
		level string
		from  int
	}{
		{"debug", 0},
		{"info", 1},
		{"warn", 2},
		{"error", 3},
		{"DEBUG", 0},
		{" Warn ", 2},
		{"", 1}, // a Config built in code
	} {
		level, from := c.level, c.from
		cfg := &Config{LogLevel: level}
		if errs := validateLogging(cfg); len(errs) != 0 {
			t.Errorf("logLevel %q refused: %v", level, errs)
		}
		var got []string
		for _, line := range logged(cfg) {
			var record struct {
				Level string `json:"level-is"`
			}
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("logLevel %q: %q is not JSON: %v", level, line, err)
			}
			got = append(got, record.Level)
		}
		if want := all[from:]; !slices.Equal(got, want) {
			t.Errorf("logLevel %q logs %v, want %v", level, got, want)
		}
	}
}

func TestLogFormatDecidesTheForm(t *testing.T) {
	for format, isJSON := range map[string]bool{"json": true, "text": false, "TEXT": false, "": true} {
		cfg := &Config{LogLevel: "error", LogFormat: format}
		if errs := validateLogging(cfg); len(errs) != 0 {
			t.Errorf("logFormat %q refused: %v", format, errs)
		}
		line := logged(cfg)[0]
		if json.Valid([]byte(line)) != isJSON {
			t.Errorf("logFormat %q wrote %q", format, line)
		}
		if !isJSON && !strings.Contains(line, "level=ERROR msg=line level-is=error") {
			t.Errorf("logFormat %q wrote %q", format, line)
		}
	}
}

func TestLogSettingsComeFromTheFileAndTheEnvironment(t *testing.T) {
	cleanEnvironment(t)
	path := writeConfig(t, "logLevel: debug\nlogFormat: text\n")
	cfg, err := LoadConfig(path)
	if err != nil || cfg.LogLevel != "debug" || cfg.LogFormat != "text" {
		t.Fatalf("from the file: %v, %v", cfg, err)
	}
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("LOG_FORMAT", "json")
	cfg, err = LoadConfig(path)
	if err != nil || cfg.LogLevel != "error" || cfg.LogFormat != "json" {
		t.Fatalf("the environment over the file: %v, %v", cfg, err)
	}
}

func TestAnUnknownLogSettingIsRefused(t *testing.T) {
	for _, c := range []struct {
		key string
		cfg Config
	}{
		{"logLevel", Config{LogLevel: "verbose"}},
		{"logLevel", Config{LogLevel: "warning"}},
		{"logFormat", Config{LogFormat: "xml"}},
	} {
		var invalid *ValueError
		if err := c.cfg.Validate(); !errors.As(err, &invalid) || len(errorsOf[*ValueError](err)) == 0 {
			t.Fatalf("%+v was accepted: %v", c.cfg, err)
		}
		if !slices.ContainsFunc(errorsOf[*ValueError](c.cfg.Validate()), func(e *ValueError) bool { return e.Key == c.key }) {
			t.Errorf("no error names %s: %v", c.key, c.cfg.Validate())
		}
	}
}
