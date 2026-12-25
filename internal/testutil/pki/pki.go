// Package pki issues certificates for tests: a CA made on the spot, the
// certificates it signs, and the files a server reads them from.
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// CA signs the certificates of a test.
type CA struct {
	// PEM is the certificate of the CA, for whoever has to trust it.
	PEM  []byte
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// Pair is a certificate and its key, in PEM.
type Pair struct{ Cert, Key []byte }

// Files are the files a certificate was written to, laid out like a mounted
// Kubernetes TLS secret.
type Files struct{ Cert, Key, CA string }

// Change alters a certificate before it is signed.
type Change func(*x509.Certificate)

// Valid sets the time a certificate is valid.
func Valid(from, until time.Time) Change {
	return func(c *x509.Certificate) { c.NotBefore, c.NotAfter = from, until }
}

// For limits what a certificate is good for. Without it the certificate is
// good for both ends of a connection, as one of a Raft node has to be.
func For(usages ...x509.ExtKeyUsage) Change {
	return func(c *x509.Certificate) { c.ExtKeyUsage = usages }
}

// Hosts replaces the names and addresses a certificate is good for.
func Hosts(hosts ...string) Change {
	return func(c *x509.Certificate) {
		c.DNSNames, c.IPAddresses = nil, nil
		for _, host := range hosts {
			if ip := net.ParseIP(host); ip != nil {
				c.IPAddresses = append(c.IPAddresses, ip)
			} else {
				c.DNSNames = append(c.DNSNames, host)
			}
		}
	}
}

// NewCA returns a CA called name that is valid for a day.
func NewCA(tb testing.TB, name string, changes ...Change) *CA {
	tb.Helper()
	ca := template(tb, name)
	ca.IsCA, ca.BasicConstraintsValid = true, true
	ca.KeyUsage = x509.KeyUsageCertSign
	for _, change := range changes {
		change(ca)
	}
	key := newKey(tb)
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		tb.Fatalf("create CA: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		tb.Fatalf("parse CA: %v", err)
	}
	return &CA{PEM: encode("CERTIFICATE", der), cert: cert, key: key}
}

// Issue signs a certificate for name. It is valid for a day, for both ends of
// a connection, and for localhost and the loopback addresses.
func (ca *CA) Issue(tb testing.TB, name string, changes ...Change) Pair {
	tb.Helper()
	leaf := template(tb, name)
	leaf.KeyUsage = x509.KeyUsageDigitalSignature
	leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	Hosts("localhost", "127.0.0.1", "::1")(leaf)
	for _, change := range changes {
		change(leaf)
	}
	key := newKey(tb)
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		tb.Fatalf("issue certificate %s: %v", name, err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		tb.Fatalf("encode key of %s: %v", name, err)
	}
	return Pair{Cert: encode("CERTIFICATE", der), Key: encode("EC PRIVATE KEY", keyDER)}
}

// Pool returns the certificate of the CA as a client trusts it.
func (ca *CA) Pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return pool
}

// TLS returns the pair for a tls.Config.
func (p Pair) TLS(tb testing.TB) tls.Certificate {
	tb.Helper()
	certificate, err := tls.X509KeyPair(p.Cert, p.Key)
	if err != nil {
		tb.Fatalf("load pair: %v", err)
	}
	return certificate
}

// Write puts a pair and the certificates of the CAs to trust into dir. It
// replaces each file in one step, so nobody reads half of one.
func Write(tb testing.TB, dir string, pair Pair, cas ...*CA) Files {
	tb.Helper()
	files := Files{Cert: filepath.Join(dir, "tls.crt"), Key: filepath.Join(dir, "tls.key"), CA: filepath.Join(dir, "ca.crt")}
	var trusted []byte
	for _, ca := range cas {
		trusted = append(trusted, ca.PEM...)
	}
	Replace(tb, files.Cert, pair.Cert)
	Replace(tb, files.Key, pair.Key)
	Replace(tb, files.CA, trusted)
	return files
}

// Replace writes data to path in one step.
func Replace(tb testing.TB, path string, data []byte) {
	tb.Helper()
	next := path + ".next"
	if err := os.WriteFile(next, data, 0o600); err != nil {
		tb.Fatalf("write %s: %v", path, err)
	}
	if err := os.Rename(next, path); err != nil {
		tb.Fatalf("replace %s: %v", path, err)
	}
}

func template(tb testing.TB, name string) *x509.Certificate {
	tb.Helper()
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		tb.Fatalf("serial number: %v", err)
	}
	now := time.Now()
	return &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
	}
}

func newKey(tb testing.TB) *ecdsa.PrivateKey {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatalf("generate key: %v", err)
	}
	return key
}

func encode(kind string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
}
