package webhookpolicy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
)

// TestExplain: every failure of a call gets words of its own, and none of them
// holds a part of the URL, as the text of the error does.
func TestExplain(t *testing.T) {
	called := func(err error) error {
		return &url.Error{Op: "Post", URL: "https://user@receiver/s3cret?token=s3cret", Err: err}
	}
	dial := func(err error) error { return called(&net.OpError{Op: "dial", Net: "tcp", Err: err}) }
	for want, err := range map[string]error{
		`destination not allowed: host "receiver" is not allowed`: called(fmt.Errorf("dial: %w", deny(ReasonHost, "host %q is not allowed", "receiver"))),
		timedOut:                         called(context.DeadlineExceeded),
		"the host name does not resolve": dial(&net.DNSError{Err: "no such host", Name: "s3cret", IsNotFound: true}),
		"the certificate was not accepted: x509: certificate signed by unknown authority": called(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}),
		"connection refused": dial(syscall.ECONNREFUSED),
		hungUp:               called(io.EOF),
		"the request failed": called(errors.New("something about s3cret")),
	} {
		if got := Explain(err); got != want || strings.Contains(got, "s3cret") {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
	for _, err := range []error{io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE} {
		if got := Explain(called(&net.OpError{Op: "read", Net: "tcp", Err: err})); got != hungUp {
			t.Errorf("%v: %q", err, got)
		}
	}
	// A name server that does not answer is a matter of time, too.
	if got := Explain(dial(&net.DNSError{Err: "i/o timeout", Name: "s3cret", IsTimeout: true})); got != timedOut {
		t.Errorf("a name server that does not answer: %q", got)
	}
}
