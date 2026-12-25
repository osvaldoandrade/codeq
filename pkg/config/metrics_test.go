package config

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestMetricsSettings(t *testing.T) {
	if got := (MetricsConfig{}).OrDefaults(); got != (MetricsConfig{MaxSeries: 2000}) {
		t.Errorf("a Config built in code has %+v", got)
	}
	path := writeConfig(t, "metrics:\n  maxSeries: 50\n")
	for _, step := range []struct {
		variable string
		want     int
	}{{"", 50}, {"70", 70}} {
		t.Setenv("METRICS_MAX_SERIES", step.variable)
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.Validate(); err != nil || cfg.Metrics.MaxSeries != step.want {
			t.Errorf("METRICS_MAX_SERIES=%q: maxSeries = %d, %v; want %d", step.variable, cfg.Metrics.MaxSeries, err, step.want)
		}
		for _, wrong := range []int{-1, 1_000_001} {
			cfg.Metrics.MaxSeries = wrong
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "metrics.maxSeries must be within [1, 1000000]") {
				t.Errorf("maxSeries %d: %v", wrong, err)
			}
		}
	}
}

// TestMetricsSettingsAreDocumented holds the table of docs/observability.md to
// the settings: every key with its variable and its default.
func TestMetricsSettingsAreDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/observability.md")
	if err != nil {
		t.Fatal(err)
	}
	settings := reflect.ValueOf(MetricsConfig{}.OrDefaults())
	for i := range settings.NumField() {
		key := "metrics." + settings.Type().Field(i).Tag.Get("yaml")
		row := fmt.Sprintf("| `%s` | `%s` | `%v` |", key, variableOf(key), settings.Field(i))
		if !strings.Contains(string(doc), row) {
			t.Errorf("docs/observability.md has no row that starts with %s", row)
		}
	}
}
