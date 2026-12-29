package server

import (
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

const (
	// maxControlBodyBytes bounds the body of every request that carries no
	// payload: a claim, a heartbeat, a nack, a progress report, a topic, a
	// schedule. limits.maxBodyBytes is for payloads and does not apply to
	// them.
	maxControlBodyBytes = 1 << 20

	// streamMessageFactor is the room a stream message has above
	// limits.maxBodyBytes, and minStreamMessageBytes what it has at least.
	streamMessageFactor   = 4
	minStreamMessageBytes = 1 << 20

	// maxStreamsPerConnection, connectTimeout, silenceTimeout, answerTimeout and
	// minPingInterval bound a connection to a gRPC listener.
	maxStreamsPerConnection = 1000
	// connectTimeout is for the handshakes of TLS and of HTTP/2, which a server
	// that stops waits for.
	connectTimeout = 10 * time.Second
	// The server sends a ping when nothing has come for silenceTimeout, and every
	// gRPC library answers it by itself. Without an answer within answerTimeout the
	// connection ends with its streams, and no Ready of a worker that has lost its
	// network goes on claiming tasks.
	silenceTimeout = 30 * time.Second
	answerTimeout  = 10 * time.Second
	// A client can send pings too, and the Go clients do: this is how a worker that
	// waits for a task finds out that the network to its node is gone. Without
	// minPingInterval gRPC allows one ping in 5 minutes, and ends the connection of
	// a client that sends more. Its library for Go sends one in 10 seconds at most.
	minPingInterval = 5 * time.Second
)

// declaredLimits returns the limits the configuration declares, with the
// default in place of each one it does not set.
func declaredLimits(cfg *config.Config) limits.Limits {
	l := cfg.Limits.OrDefaults()
	return limits.Limits{
		MaxBodyBytes:               l.MaxBodyBytes,
		MaxDelaySeconds:            l.MaxDelaySeconds,
		MaxLeaseSeconds:            l.MaxLeaseSeconds,
		MaxCreateBatch:             l.MaxCreateBatch,
		MaxResultBatch:             l.MaxResultBatch,
		MaxClaimBatch:              l.MaxClaimBatch,
		MinScheduleIntervalSeconds: l.MinScheduleIntervalSeconds,
		TenantMaxInFlight:          l.TenantMaxInFlight,
		MaxReadyPerStream:          *l.MaxReadyPerStream,
		MaxQueuedPerQueue:          l.MaxQueuedPerQueue,
		MaxSchedulesPerTenant:      l.MaxSchedulesPerTenant,
		MaxTopicsPerTenant:         l.MaxTopicsPerTenant,
		MaxSubscriptionsPerTopic:   l.MaxSubscriptionsPerTopic,
	}
}

// maxStreamMessageBytes is the largest message the gRPC listeners receive. It
// follows limits.maxBodyBytes and leaves room for the other fields of a batch,
// so a message somewhat over the limit is still read and its acks say
// payload_too_large. A larger one ends the stream with RESOURCE_EXHAUSTED.
func maxStreamMessageBytes(declared limits.Limits) int {
	return int(max(streamMessageFactor*declared.MaxBodyBytes, minStreamMessageBytes))
}
