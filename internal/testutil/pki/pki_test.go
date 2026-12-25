package pki

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"testing"
	"time"
)

func TestIssuedCertificates(t *testing.T) {
	ca, other := NewCA(t, "ca"), NewCA(t, "other")
	from, until := time.Now().Add(-time.Minute).Truncate(time.Second), time.Now().Add(time.Hour).Truncate(time.Second)
	for name, tc := range map[string]struct {
		pair  Pair
		host  string
		roots *x509.CertPool
		usage x509.ExtKeyUsage
		valid bool
	}{
		"the loopback address": {ca.Issue(t, "a"), "127.0.0.1", ca.Pool(), x509.ExtKeyUsageServerAuth, true},
		"as a client":          {ca.Issue(t, "a"), "localhost", ca.Pool(), x509.ExtKeyUsageClientAuth, true},
		"another CA":           {ca.Issue(t, "a"), "localhost", other.Pool(), x509.ExtKeyUsageServerAuth, false},
		"another host":         {ca.Issue(t, "a", Hosts("node-1", "10.0.0.1")), "localhost", ca.Pool(), x509.ExtKeyUsageServerAuth, false},
		"a host by address":    {ca.Issue(t, "a", Hosts("node-1", "10.0.0.1")), "10.0.0.1", ca.Pool(), x509.ExtKeyUsageServerAuth, true},
		"another use":          {ca.Issue(t, "a", For(x509.ExtKeyUsageServerAuth)), "localhost", ca.Pool(), x509.ExtKeyUsageClientAuth, false},
		"another time":         {ca.Issue(t, "a", Valid(from.Add(-time.Hour), from)), "localhost", ca.Pool(), x509.ExtKeyUsageServerAuth, false},
	} {
		_, err := tc.pair.TLS(t).Leaf.Verify(x509.VerifyOptions{DNSName: tc.host, Roots: tc.roots, KeyUsages: []x509.ExtKeyUsage{tc.usage}})
		if (err == nil) != tc.valid {
			t.Errorf("%s: Verify = %v, want valid = %v", name, err, tc.valid)
		}
	}
	if leaf := ca.Issue(t, "a", Valid(from, until)).TLS(t).Leaf; !leaf.NotBefore.Equal(from) || !leaf.NotAfter.Equal(until) {
		t.Errorf("valid from %v until %v, want %v and %v", leaf.NotBefore, leaf.NotAfter, from, until)
	}
}

func TestWrittenFiles(t *testing.T) {
	ca := NewCA(t, "ca")
	dir := t.TempDir()
	files := Write(t, dir, ca.Issue(t, "first"), ca)
	if again := Write(t, dir, ca.Issue(t, "second"), ca, NewCA(t, "other")); again != files {
		t.Errorf("written to %v, want the same files as before, %v", again, files)
	}
	certificate, err := tls.LoadX509KeyPair(files.Cert, files.Key)
	if err != nil || certificate.Leaf.Subject.CommonName != "second" {
		t.Errorf("the files hold %v, %v; want the second pair", certificate.Leaf, err)
	}
	trusted, err := os.ReadFile(files.CA)
	if pool := x509.NewCertPool(); err != nil || !pool.AppendCertsFromPEM(trusted) {
		t.Errorf("the CA file: %q, %v", trusted, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 3 {
		t.Errorf("the directory holds %v, %v; want the three files only", entries, err)
	}
}
