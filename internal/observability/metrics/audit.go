package metrics

import "github.com/prometheus/client_golang/prometheus"

// AuditWriteFailures counts administrative actions whose audit record could not
// be stored. The action stays as it was answered, and the log line of the
// failure has every field of the record.
var AuditWriteFailures = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: namespace,
	Name:      "audit_write_failures_total",
	Help:      "Administrative actions whose audit record could not be stored; the log has the record.",
})

func init() {
	prometheus.MustRegister(AuditWriteFailures)
}
