package metrics

import "github.com/prometheus/client_golang/prometheus"

// Transport security (docs/security/transport.md). The setting label is a key
// of the configuration, such as tls.http.certFile, so it has a handful of
// values.
var (
	// TLSCertificateExpiry is when the certificates in use expire. A file with
	// several reports the one that expires first.
	TLSCertificateExpiry = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "tls_certificate_expiry_timestamp_seconds",
		Help:      "Unix time at which the certificates in use expire, labeled by the setting that names their file; the earliest one of a file with several.",
	}, []string{"setting"})

	// TLSReloadsTotal counts what became of certificate files that changed. It
	// counts a failure each time the files are looked at, so it grows for as
	// long as the server runs with older certificates than the ones on disk.
	TLSReloadsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "tls_reloads_total",
		Help:      "Reads of changed certificate files, labeled by the block of the configuration and outcome (ok, failed); failed grows for as long as the files on disk cannot be used.",
	}, []string{"setting", labelOutcome})

	// RaftConnectionsTotal counts the connections of the Raft port while
	// tls.raft.mode is permissive or strict. Accepted plaintext ones tell an
	// operator which step of the switch the peers have reached.
	RaftConnectionsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "raft_connections_total",
		Help:      "Raft connections while tls.raft.mode is permissive or strict, labeled by direction (accepted, dialed) and outcome (tls, plaintext, failed).",
	}, []string{"direction", labelOutcome})
)

func init() {
	prometheus.MustRegister(TLSCertificateExpiry, TLSReloadsTotal, RaftConnectionsTotal)
}
