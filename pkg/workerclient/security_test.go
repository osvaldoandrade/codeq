package workerclient_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// journal is a log that a test can read while a client writes it.
type journal struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (j *journal) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.text.Write(p)
}

func (j *journal) has(text string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return strings.Contains(j.text.String(), text)
}

// The connection is encrypted when TLS is set, whatever the dial options say. It is in
// plaintext without a word only when the caller asked for that.
func TestHowTheConnectionIsSecured(t *testing.T) {
	ca := pki.NewCA(t, "codeq")
	certificate := ca.Issue(t, "server")
	files := pki.Write(t, t.TempDir(), certificate, ca)
	secure := startServer(t, func(cfg *config.Config) {
		cfg.TLS.WorkerStream = config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: "require"}
	})
	open := startServer(t)
	https := httptest.NewUnstartedServer(open.App.Engine)
	https.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate.TLS(t)}, ClientCAs: ca.Pool(), ClientAuth: tls.RequireAndVerifyClientCert}
	https.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError) // of the handshakes that fail
	https.StartTLS()
	defer https.Close()

	own := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool(), Certificates: []tls.Certificate{ca.Issue(t, "client").TLS(t)}}
	noCertificate := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool()}
	system := &tls.Config{MinVersion: tls.VersionTLS12}
	encrypted := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(own))}
	plaintext := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	stream, streamTLS := open.Config.WorkerStreamAddr, secure.Config.WorkerStreamAddr
	url, urlTLS := "http://"+open.Address, https.URL
	urlOfTLS := strings.Replace(urlTLS, "https", "http", 1)

	for name, c := range map[string]struct {
		cfg                 workerclient.Config
		connects, complains bool
	}{
		"TLS":                                 {workerclient.Config{Addr: streamTLS, TLS: own}, true, false},
		"TLS and a plaintext dial option":     {workerclient.Config{Addr: streamTLS, TLS: own, DialOptions: plaintext}, true, false},
		"TLS without a certificate":           {workerclient.Config{Addr: streamTLS, TLS: noCertificate}, false, false},
		"TLS with the CAs of the system":      {workerclient.Config{Addr: streamTLS, TLS: system}, false, false},
		"TLS to a server without":             {workerclient.Config{Addr: stream, TLS: own}, false, false},
		"insecure":                            {workerclient.Config{Addr: stream, Insecure: true}, true, false},
		"insecure to a server with TLS":       {workerclient.Config{Addr: streamTLS, Insecure: true}, false, false},
		"insecure and a dial option with TLS": {workerclient.Config{Addr: streamTLS, Insecure: true, DialOptions: encrypted}, true, false},
		"a dial option with TLS":              {workerclient.Config{Addr: streamTLS, DialOptions: encrypted}, true, false},
		"a plaintext dial option":             {workerclient.Config{Addr: stream, DialOptions: plaintext}, true, false},
		"nothing":                             {workerclient.Config{Addr: stream}, true, true},

		"HTTP with TLS":                            {workerclient.Config{HTTPBaseURL: urlTLS, TLS: own}, true, false},
		"HTTP with TLS without a certificate":      {workerclient.Config{HTTPBaseURL: urlTLS, TLS: noCertificate}, false, false},
		"HTTP with TLS and the CAs of the system":  {workerclient.Config{HTTPBaseURL: urlTLS}, false, false},
		"HTTP with the transport of the caller":    {workerclient.Config{HTTPBaseURL: urlTLS, HTTPTransport: &http.Transport{TLSClientConfig: own}}, true, false},
		"HTTP that is insecure":                    {workerclient.Config{HTTPBaseURL: url, Insecure: true}, true, false},
		"HTTP that is insecure to one with TLS":    {workerclient.Config{HTTPBaseURL: urlOfTLS, Insecure: true}, false, false},
		"HTTP with nothing":                        {workerclient.Config{HTTPBaseURL: url}, true, true},
		"HTTP with nothing, but a transport of it": {workerclient.Config{HTTPBaseURL: url, HTTPTransport: &http.Transport{}}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			var log journal
			c.cfg.Token, c.cfg.Logger = token, slog.New(slog.NewTextHandler(&log, nil))
			client, err := workerclient.New(c.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ended := make(chan error, 1)
			go func() {
				ended <- client.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result { return workerclient.Defer(0, "") })
			}()
			// The server refuses a claim for no command, and says that only to a client
			// that it has let in. The others go on trying.
			connected := false
			wait.Until(t, wait.DefaultTimeout, "the worker to get an answer or none", func() bool {
				select {
				case err = <-ended:
					connected = errors.Is(err, domain.ErrInvalidRequest)
					return true
				default:
					return log.has("no tasks can be claimed")
				}
			})
			if connected != c.connects {
				t.Errorf("connected = %v (%v), want %v, with the log %s", connected, err, c.connects, &log.text)
			}
			if complained := log.has("is not encrypted"); complained != c.complains {
				t.Errorf("logged %q, want a warning = %v", &log.text, c.complains)
			}
		})
	}
}
