package metrics

import (
	"runtime"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
)

// buildInfoLabels scrapes the default registry and returns the labels of the
// codeq_build_info sample, which must be the only one and have the value 1.
func buildInfoLabels(t *testing.T) map[string]string {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "codeq_build_info" {
			continue
		}
		samples := family.GetMetric()
		if len(samples) != 1 || samples[0].GetGauge().GetValue() != 1 {
			t.Fatalf("codeq_build_info = %v, want one sample with the value 1", samples)
		}
		labels := map[string]string{}
		for _, label := range samples[0].GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		return labels
	}
	t.Fatal("codeq_build_info is not registered")
	return nil
}

// The package registers its collectors before main stamps the build, so the
// metric must show the build as it is when scraped.
func TestBuildInfoReportsTheBuildAtScrapeTime(t *testing.T) {
	t.Cleanup(func() { buildinfo.Stamp("", "", "") })

	buildinfo.Stamp("", "", "")
	unstamped := buildInfoLabels(t)
	if unstamped["version"] != buildinfo.DevVersion || unstamped["go_version"] != runtime.Version() {
		t.Fatalf("labels of an unstamped build = %v", unstamped)
	}

	buildinfo.Stamp("1.2.3", "0123abc", "2026-12-25T10:00:00Z")
	got := buildInfoLabels(t)
	want := map[string]string{"version": "1.2.3", "commit": "0123abc", "go_version": runtime.Version()}
	if len(got) != len(want) {
		t.Fatalf("labels = %v, want exactly %v", got, want)
	}
	for name, value := range want {
		if got[name] != value {
			t.Errorf("label %s = %q, want %q", name, got[name], value)
		}
	}
}
