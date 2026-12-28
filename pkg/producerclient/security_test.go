package producerclient_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// The connection is encrypted when TLS is set, whatever the dial options say. It is in
// plaintext without a word only when the caller asked for that.
func TestHowTheConnectionIsSecured(t *testing.T) {
	ca := pki.NewCA(t, "codeq")
	certificate := ca.Issue(t, "server")
	files := pki.Write(t, t.TempDir(), certificate, ca)
	secure := startServer(t, func(cfg *config.Config) {
		cfg.TLS.ProducerStream = config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: "require"}
	})
	open := startServer(t)
	https := httptest.NewUnstartedServer(open.App.Engine)
	https.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate.TLS(t)}, ClientCAs: ca.Pool(), ClientAuth: tls.RequireAndVerifyClientCert}
	https.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError) // of the handshakes that fail
	https.StartTLS()
	t.Cleanup(https.Close)

	own := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool(), Certificates: []tls.Certificate{ca.Issue(t, "client").TLS(t)}}
	noCertificate := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool()}
	system := &tls.Config{MinVersion: tls.VersionTLS12}
	encrypted := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(own))}
	plaintext := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	stream, streamTLS := open.Config.ProducerStreamAddr, secure.Config.ProducerStreamAddr
	url, urlTLS := "http://"+open.Address, https.URL
	urlOfTLS := strings.Replace(urlTLS, "https", "http", 1)

	for name, tc := range map[string]struct {
		cfg                 producerclient.Config
		connects, complains bool
	}{
		"TLS":                                 {producerclient.Config{Addr: streamTLS, TLS: own}, true, false},
		"TLS and a plaintext dial option":     {producerclient.Config{Addr: streamTLS, TLS: own, DialOptions: plaintext}, true, false},
		"TLS without a certificate":           {producerclient.Config{Addr: streamTLS, TLS: noCertificate}, false, false},
		"TLS with the CAs of the system":      {producerclient.Config{Addr: streamTLS, TLS: system}, false, false},
		"TLS to a server without":             {producerclient.Config{Addr: stream, TLS: own}, false, false},
		"insecure":                            {producerclient.Config{Addr: stream, Insecure: true}, true, false},
		"insecure to a server with TLS":       {producerclient.Config{Addr: streamTLS, Insecure: true}, false, false},
		"insecure and a dial option with TLS": {producerclient.Config{Addr: streamTLS, Insecure: true, DialOptions: encrypted}, true, false},
		"a dial option with TLS":              {producerclient.Config{Addr: streamTLS, DialOptions: encrypted}, true, false},
		"a plaintext dial option":             {producerclient.Config{Addr: stream, DialOptions: plaintext}, true, false},
		"nothing":                             {producerclient.Config{Addr: stream}, true, true},

		"HTTP with TLS":                            {producerclient.Config{HTTPBaseURL: urlTLS, TLS: own}, true, false},
		"HTTP with TLS without a certificate":      {producerclient.Config{HTTPBaseURL: urlTLS, TLS: noCertificate}, false, false},
		"HTTP with TLS and the CAs of the system":  {producerclient.Config{HTTPBaseURL: urlTLS}, false, false},
		"HTTP with the transport of the caller":    {producerclient.Config{HTTPBaseURL: urlTLS, HTTPTransport: &http.Transport{TLSClientConfig: own}}, true, false},
		"HTTP that is insecure":                    {producerclient.Config{HTTPBaseURL: url, Insecure: true}, true, false},
		"HTTP that is insecure to one with TLS":    {producerclient.Config{HTTPBaseURL: urlOfTLS, Insecure: true}, false, false},
		"HTTP with nothing":                        {producerclient.Config{HTTPBaseURL: url}, true, true},
		"HTTP with nothing, but a transport of it": {producerclient.Config{HTTPBaseURL: url, HTTPTransport: &http.Transport{}}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var log bytes.Buffer
			tc.cfg.Token, tc.cfg.Logger = token, slog.New(slog.NewTextHandler(&log, nil))
			c, err := producerclient.New(tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			limit := wait.DefaultTimeout
			if !tc.connects {
				limit = time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			_, err = c.Produce(ctx, producerclient.CreateRequest{Command: command})
			switch {
			case (err == nil) != tc.connects:
				t.Errorf("Produce returned %v, want a task = %v", err, tc.connects)
			case tc.connects:
			case !strings.Contains(err.Error(), "the last try: ") && !strings.Contains(err.Error(), "producerclient: HTTPBaseURL: "):
				t.Errorf("Produce returned %v, want why there is no connection", err)
			}
			if tc.cfg.Addr != "" {
				sess, err := c.Connect(ctx)
				if (err == nil) != tc.connects {
					t.Errorf("Connect returned %v, want a session = %v", err, tc.connects)
				}
				if err == nil {
					_ = sess.Close()
				}
			}
			if complained := strings.Contains(log.String(), "is not encrypted"); complained != tc.complains {
				t.Errorf("logged %q, want a warning = %v", log.String(), tc.complains)
			}
		})
	}
}
