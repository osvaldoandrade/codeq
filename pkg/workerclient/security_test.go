package workerclient_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// The connection is encrypted when TLS is set, whatever the dial options say.
// It is in plaintext without a word only when the caller asked for that.
func TestHowTheConnectionIsSecured(t *testing.T) {
	ca := pki.NewCA(t, "codeq")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "server"), ca)
	secure := newFixture(t, func(cfg *config.Config) {
		cfg.TLS.WorkerStream = config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: "require"}
	})
	defer secure.stop()
	open := newFixture(t)
	defer open.stop()

	own := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool(), Certificates: []tls.Certificate{ca.Issue(t, "client").TLS(t)}}
	encrypted := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(own))}
	plaintext := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	for name, tc := range map[string]struct {
		server    *fixture
		cfg       workerclient.Config
		connects  bool
		complains bool
	}{
		"TLS":                                 {secure, workerclient.Config{TLS: own}, true, false},
		"TLS and a plaintext dial option":     {secure, workerclient.Config{TLS: own, DialOptions: plaintext}, true, false},
		"TLS without a certificate":           {secure, workerclient.Config{TLS: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool()}}, false, false},
		"TLS with the CAs of the system":      {secure, workerclient.Config{TLS: &tls.Config{MinVersion: tls.VersionTLS12}}, false, false},
		"TLS to a server without":             {open, workerclient.Config{TLS: own}, false, false},
		"insecure":                            {open, workerclient.Config{Insecure: true}, true, false},
		"insecure to a server with TLS":       {secure, workerclient.Config{Insecure: true}, false, false},
		"insecure and a dial option with TLS": {secure, workerclient.Config{Insecure: true, DialOptions: encrypted}, true, false},
		"a dial option with TLS":              {secure, workerclient.Config{DialOptions: encrypted}, true, false},
		"a plaintext dial option":             {open, workerclient.Config{DialOptions: plaintext}, true, false},
		"nothing":                             {open, workerclient.Config{}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			tc.cfg.Addr, tc.cfg.Token = tc.server.streamAddr, "dev-token"
			tc.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
			c, err := workerclient.New(tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			// The server refuses a claim for no command, and answers that only to
			// a client it has let in.
			err = c.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result { return workerclient.Abandon() })
			connected := errors.Is(err, domain.ErrInvalidRequest)
			if connected != tc.connects {
				t.Errorf("connected = %v (%v), want %v", connected, err, tc.connects)
			}
			if complained := strings.Contains(log.String(), "is not encrypted"); complained != tc.complains {
				t.Errorf("logged %q, want a warning = %v", log.String(), tc.complains)
			}
		})
	}

	if _, err := workerclient.New(workerclient.Config{Addr: open.streamAddr, Token: "dev-token", TLS: own, Insecure: true}); err == nil {
		t.Error("a client that is told to use TLS and not to was made")
	}
}
