package webhookpolicy

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"syscall"
)

const (
	timedOut = "no answer in time"
	hungUp   = "the connection was closed without an answer"
)

// Explain says why a call has failed, in words that a log, a span or an answer may
// show. The text of an error of net/http holds the URL of the call, and that can
// hold credentials.
func Explain(err error) string {
	var (
		denied  *DeniedError
		timeout net.Error
		name    *net.DNSError
		cert    *tls.CertificateVerificationError
	)
	switch {
	case errors.As(err, &denied):
		return denied.Error()
	case errors.As(err, &timeout) && timeout.Timeout():
		return timedOut
	case errors.As(err, &name):
		return "the host name does not resolve"
	case errors.As(err, &cert):
		return "the certificate was not accepted: " + cert.Err.Error()
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return hungUp
	default:
		return "the request failed"
	}
}
