package cli

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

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
	{"ca-cert", "CODEQ_CA_CERT", "PEM file with the CAs that the certificate of the server is checked against, instead of the ones of the system"},
	{"client-cert", "CODEQ_CLIENT_CERT", "PEM file with the certificate for a server that asks for one"},
	{"client-key", "CODEQ_CLIENT_KEY", "PEM file with the key of --client-cert"},
}

// files returns where the settings of tlsFiles are kept, in the same order.
func (s *tlsSettings) files() []*string {
	return []*string{&s.CACert, &s.ClientCert, &s.ClientKey}
}

// addFlags adds the global flags to root.
func (s *tlsSettings) addFlags(root *cobra.Command) {
	for i, path := range s.files() {
		file := tlsFiles[i]
		root.PersistentFlags().StringVar(path, file.flag, getenv(file.variable, ""), file.usage)
	}
	root.PersistentFlags().BoolVar(&s.Insecure, flagInsecure, getenvBool(envInsecure, false),
		"Do not check the certificate of the server; whoever answers receives the token")
}

// useSaved takes what neither a flag nor the environment has set from the
// profile.
func (s *tlsSettings) useSaved(cmd *cobra.Command, saved tlsSettings) {
	unset := func(flag, variable string) bool {
		return !cmd.Flags().Changed(flag) && getenv(variable, "") == ""
	}
	values := saved.files()
	for i, path := range s.files() {
		if unset(tlsFiles[i].flag, tlsFiles[i].variable) {
			*path = *values[i]
		}
	}
	if unset(flagInsecure, envInsecure) {
		s.Insecure = saved.Insecure
	}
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

// transport returns what the requests to the server go through: the default
// of net/http, with the settings.
func (s *tlsSettings) transport() (http.RoundTripper, error) {
	standard, ok := http.DefaultTransport.(*http.Transport)
	if *s == (tlsSettings{}) || !ok {
		return http.DefaultTransport, nil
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
	custom := standard.Clone()
	custom.TLSClientConfig = config
	return custom, nil
}
