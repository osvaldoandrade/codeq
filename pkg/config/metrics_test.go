package config

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestMetricsSettings(t *testing.T) {
	if got := (MetricsConfig{}).OrDefaults(); got != (MetricsConfig{MaxSeries: 2000, SampleIntervalSeconds: 15}) {
		t.Errorf("a Config built in code has %+v", got)
	}
	path := writeConfig(t, "metrics:\n  maxSeries: 50\n  tenantLabel: true\n  sampleIntervalSeconds: 30\n")
	for _, step := range []struct {
		name      string
		variables map[string]string
		want      MetricsConfig
	}{
		{"the file", nil, MetricsConfig{MaxSeries: 50, TenantLabel: true, SampleIntervalSeconds: 30}},
		{
			"the environment",
			map[string]string{"METRICS_MAX_SERIES": "70", "METRICS_TENANT_LABEL": "false", "METRICS_SAMPLE_INTERVAL_SECONDS": "5"},
			MetricsConfig{MaxSeries: 70, SampleIntervalSeconds: 5},
		},
	} {
		for name, value := range step.variables {
			t.Setenv(name, value)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.Validate(); err != nil || cfg.Metrics != step.want {
			t.Errorf("%s: %+v, %v; want %+v", step.name, cfg.Metrics, err, step.want)
		}
	}
	for key, wrong := range map[string]struct {
		settings []MetricsConfig
		highest  int
	}{
		"metrics.maxSeries":             {[]MetricsConfig{{MaxSeries: -1}, {MaxSeries: 1_000_001}}, 1_000_000},
		"metrics.sampleIntervalSeconds": {[]MetricsConfig{{SampleIntervalSeconds: -1}, {SampleIntervalSeconds: 3601}}, 3600},
	} {
		for _, settings := range wrong.settings {
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Metrics = settings
			want := fmt.Sprintf("%s must be within [1, %d]", key, wrong.highest)
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%+v: %v, want %q", settings, err, want)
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
