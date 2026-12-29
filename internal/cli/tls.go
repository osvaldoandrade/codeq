package cli

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
)

// connectIn is how long a connection to the server may take, and its handshake.
const connectIn = 5 * time.Second

// tlsSettings say how to connect to a codeQ server with an https:// URL. They
// come from the global flags, from the environment and from the profile, in
// this order. The calls to the IAM do not use them.
type tlsSettings struct {
	CACert     string `yaml:"caCert,omitempty"`
	ClientCert string `yaml:"clientCert,omitempty"`
	ClientKey  string `yaml:"clientKey,omitempty"`
	Insecure   bool   `yaml:"insecure,omitempty"`
}

const (
	flagInsecure = "insecure"
	envInsecure  = "CODEQ_INSECURE"
)

// tlsFile is a setting that names a file.
type tlsFile struct{ flag, variable, usage string }

var tlsFiles = []tlsFile{
	{"ca-cert", "CODEQ_CA_CERT", "PEM file with the CAs to trust, instead of the ones of the system"},
	{"client-cert", "CODEQ_CLIENT_CERT", "PEM file with the certificate for a server that asks for one"},
	{"client-key", "CODEQ_CLIENT_KEY", "PEM file with the key of --client-cert"},
}

// files returns where the settings of tlsFiles are kept, in the same order.
func (s *tlsSettings) files() []*string {
	return []*string{&s.CACert, &s.ClientCert, &s.ClientKey}
}

// save puts what the flags of cmd have set into the settings of a profile. An
// empty value removes one. The paths become absolute, because a profile is
// used from every directory.
func (s *tlsSettings) save(cmd *cobra.Command, profile *tlsSettings) error {
	values := s.files()
	for i, path := range profile.files() {
		if !cmd.Flags().Changed(tlsFiles[i].flag) {
			continue
		}
		*path = *values[i]
		if *path == "" {
			continue
		}
		absolute, err := filepath.Abs(*path)
		if err != nil {
			return fmt.Errorf("--%s: %w", tlsFiles[i].flag, err)
		}
		*path = absolute
	}
	if cmd.Flags().Changed(flagInsecure) {
		profile.Insecure = s.Insecure
	}
	return nil
}

// transport returns what the requests to the server go through. It keeps a connection for
// every task of a worker, and finds out in seconds that nobody is there.
func (s *tlsSettings) transport() (http.RoundTripper, error) {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: connectIn}).DialContext,
		TLSHandshakeTimeout:   connectIn,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   1024,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if *s == (tlsSettings{}) {
		return outspoken{transport}, nil
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.CACert != "" {
		pem, err := os.ReadFile(filepath.Clean(s.CACert))
		if err != nil {
			return nil, fmt.Errorf("--ca-cert: %w", err)
		}
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("--ca-cert: %s holds no certificate in PEM", s.CACert)
		}
	}
	if (s.ClientCert == "") != (s.ClientKey == "") {
		return nil, errors.New("--client-cert and --client-key go together")
	}
	if s.ClientCert != "" {
		certificate, err := tls.LoadX509KeyPair(s.ClientCert, s.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("--client-cert and --client-key: %w", err)
		}
		config.Certificates = []tls.Certificate{certificate}
	}
	if s.Insecure {
		// The operator asked for it, with a flag that says what it costs.
		config.InsecureSkipVerify = true
	}
	transport.TLSClientConfig = config
	return outspoken{transport}, nil
}
