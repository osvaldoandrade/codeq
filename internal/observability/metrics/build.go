package metrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
)

// buildInfoCollector exports codeq_build_info: the constant 1, labeled with
// the version, the commit and the Go version of the running binary. It reads
// the build on every scrape instead of once at registration, because this
// package is initialized before main stamps the build.
type buildInfoCollector struct {
	desc *prometheus.Desc
}

func newBuildInfoCollector() buildInfoCollector {
	return buildInfoCollector{desc: prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "", "build_info"),
		"Build of the running codeQ binary; the value is always 1.",
		[]string{"version", "commit", "go_version"}, nil,
	)}
}

// Describe sends the one descriptor of the collector.
func (c buildInfoCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

// Collect sends the build of the running binary.
func (c buildInfoCollector) Collect(ch chan<- prometheus.Metric) {
	build := buildinfo.Get()
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, 1, build.Version, build.Commit, build.GoVersion)
}

func init() {
	prometheus.MustRegister(newBuildInfoCollector())
}
