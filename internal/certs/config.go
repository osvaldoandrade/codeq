package certs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"slices"
	"time"
)

// Server returns the configuration of a listener that presents the
// certificate and checks the ones of its clients against the CA, as
// base.ClientAuth asks for. Every handshake uses what the files held when they
// were last read.
func (s *Source) Server(base *tls.Config) *tls.Config {
	listener := base.Clone()
	listener.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		c := s.current.Load()
		handshake := base.Clone()
		handshake.Time = s.now
		handshake.Certificates = []tls.Certificate{*c.certificate}
		handshake.ClientCAs = c.pool
		return handshake, nil
	}
	return listener
}

// Peer returns the configuration to connect to a node of the same cluster: it
// presents the certificate and takes any that chains to the CA.
func (s *Source) Peer(base *tls.Config) *tls.Config {
	peer := base.Clone()
	peer.Time = s.now
	peer.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		return s.current.Load().certificate, nil
	}
	// The CA says who belongs to the cluster, and there is no name to compare
	// (ADR 0022). crypto/tls checks the chain only together with a name, so its
	// own check is off and VerifyConnection makes the one that counts. It runs
	// in every handshake, and an error ends the connection before anything is
	// sent on it.
	peer.InsecureSkipVerify = true
	peer.VerifyConnection = func(state tls.ConnectionState) error {
		return verify(state.PeerCertificates, s.current.Load().pool, x509.ExtKeyUsageServerAuth, s.now())
	}
	return peer
}

// Dialer opens the TLS connections of the clients inside the server that call
// the HTTP listener of another node. They share one, so all of them trust the
// same CA and present the same certificate.
type Dialer struct {
	// CA is the CA of the listeners. Without one the CAs of the system count.
	CA *Source
	// Own has the certificate to present to a listener that asks for one, nil
	// for none. It is the one the node's own HTTP listener presents.
	Own *Source
	// Required says that the listeners refuse a client without a certificate.
	// A connection fails here, then, when they would not take the one of Own.
	// With TLS 1.3 a listener says so only after the client has sent its
	// request, and the client could not tell whether it was carried out.
	Required bool
	// Timeout bounds the connect and the handshake together.
	Timeout time.Duration
}

// DialTLS connects to addr and completes the handshake. It is made for
// http.Transport.DialTLSContext: the TLSClientConfig of a transport could not
// follow a CA that changes.
func (d *Dialer) DialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if d.CA != nil {
		config.RootCAs, config.Time = d.CA.current.Load().pool, d.CA.now
	}
	switch {
	case d.Own == nil:
	case d.Required:
		config.GetClientCertificate = d.Own.forClient
	default:
		config.GetClientCertificate = d.Own.ifAccepted
	}
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: d.Timeout, KeepAlive: keepAlive}, Config: config}
	return dialer.DialContext(ctx, network, addr)
}

const keepAlive = 30 * time.Second

// forClient returns the certificate for a listener that asks a client for one,
// or why the listener would not take it.
func (s *Source) forClient(request *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	c := s.current.Load()
	leaf := c.chain[0]
	err := outOfTime(leaf, s.now())
	if err == nil && !forClients(leaf) {
		err = x509.CertificateInvalidError{Cert: leaf, Reason: x509.IncompatibleUsage}
	}
	if err == nil {
		err = request.SupportsCertificate(c.certificate)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %s: peers would refuse it as the certificate of a client: %w", s.files.certSetting(), s.files.Cert, err)
	}
	return c.certificate, nil
}

// ifAccepted is forClient for a listener that lets a client without a
// certificate in, but not one whose certificate it does not take. The empty
// certificate presents nothing.
func (s *Source) ifAccepted(request *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	if certificate, err := s.forClient(request); err == nil {
		return certificate, nil
	}
	return &tls.Certificate{}, nil
}

// forClients reports whether a client may present the certificate. One that
// lists no use is good for all of them.
func forClients(certificate *x509.Certificate) bool {
	uses := certificate.ExtKeyUsage
	return len(uses) == 0 || slices.Contains(uses, x509.ExtKeyUsageClientAuth) || slices.Contains(uses, x509.ExtKeyUsageAny)
}
