package server

import (
	"crypto/x509"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// A node presents the certificate of its HTTP listener to the peers it calls.
// When they require one it has to be good for a client too, and the operator
// learns that it is not before the server starts.
func TestTheCertificateOfTheHTTPListenerIsShownToPeers(t *testing.T) {
	ca := pki.NewCA(t, "cluster")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, topicNodeOne, pki.For(x509.ExtKeyUsageServerAuth)), ca)
	peers := func(scheme string) map[string]string {
		return map[string]string{topicNodeOne: "https://node-1:8080", topicNodeTwo: scheme + "://node-2:8080"}
	}
	for name, tc := range map[string]struct {
		raft       config.RaftConfig
		clientAuth string
		refused    bool
	}{
		"peers require one":          {config.RaftConfig{Enabled: true, SelfID: topicNodeOne, PeerHTTPAddrs: peers("https")}, "require", true},
		"peers take one":             {config.RaftConfig{Enabled: true, SelfID: topicNodeOne, PeerHTTPAddrs: peers("https")}, "request", false},
		"peers are called without":   {config.RaftConfig{Enabled: true, SelfID: topicNodeOne, PeerHTTPAddrs: peers("http")}, "require", false},
		"no peer is called":          {config.RaftConfig{Enabled: true, SelfID: topicNodeOne}, "require", false},
		"the server runs on its own": {config.RaftConfig{SelfID: topicNodeOne, PeerHTTPAddrs: peers("https")}, "require", false},
	} {
		cfg := &config.Config{Raft: tc.raft}
		cfg.TLS.HTTP = config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: tc.clientAuth}
		notes, err := CheckCertificates(cfg)
		if refused := err != nil && strings.Contains(err.Error(), "tls.http.certFile") && strings.Contains(err.Error(), "certificate of a client"); refused != tc.refused || !tc.refused && err != nil || len(notes) > 0 {
			t.Errorf("%s: %v (notes %v), want refused = %v", name, err, notes, tc.refused)
		}
	}
}

// The CA of the peers is read like every other file: a mistake in it stops
// the start of a node that has peers, and nobody else needs it.
func TestTheCAOfThePeersIsRead(t *testing.T) {
	cfg := &config.Config{Raft: config.RaftConfig{Enabled: true, PeerHTTPCAFile: filepath.Join(t.TempDir(), "ca.crt")}}
	notes, err := CheckCertificates(cfg)
	if err != nil || len(notes) != 1 || !strings.HasPrefix(notes[0], "raft.peerHTTPCAFile: ") {
		t.Errorf("a file that is not there: %v, notes %v; want one note", err, notes)
	}
	pki.Replace(t, cfg.Raft.PeerHTTPCAFile, []byte("no certificate"))
	if _, err := CheckCertificates(cfg); err == nil || !strings.HasPrefix(err.Error(), "raft.peerHTTPCAFile: ") {
		t.Errorf("a file without a certificate: %v, want it refused", err)
	}
	cfg.Raft.Enabled = false
	if notes, err := CheckCertificates(cfg); err != nil || len(notes) > 0 {
		t.Errorf("without Raft: %v, notes %v; want the file left alone", err, notes)
	}
}
