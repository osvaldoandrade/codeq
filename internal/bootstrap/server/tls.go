package server

import (
	"context"
	"crypto/tls"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/osvaldoandrade/codeq/internal/certs"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The blocks of the configuration that name certificates, which is how the
// log, the metrics and the errors call them.
const (
	settingTLSHTTP           = "tls.http"
	settingTLSWorkerStream   = "tls.workerStream"
	settingTLSProducerStream = "tls.producerStream"
)

// transportTLS holds the certificates of the server (ADR 0022).
type transportTLS struct {
	// sources has the files by their setting.
	sources map[string]*certs.Source
	// http, workerStream and producerStream are the listeners. One that is nil
	// speaks plaintext.
	http, workerStream, producerStream *tls.Config
}

// openTLS reads the certificates that the listeners of this server need. The
// error joins everything that is wrong with them.
func openTLS(cfg *config.Config, logger *slog.Logger) (*transportTLS, error) {
	t := &transportTLS{sources: make(map[string]*certs.Source)}
	var errs []error
	for _, files := range certificateFiles(cfg) {
		source, err := certs.Open(files, logger)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		t.sources[files.Setting] = source
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	blocks := cfg.TLS.Effective()
	t.http = t.listener(settingTLSHTTP, blocks.HTTP, "h2", "http/1.1")
	t.workerStream = t.listener(settingTLSWorkerStream, blocks.WorkerStream)
	t.producerStream = t.listener(settingTLSProducerStream, blocks.ProducerStream)
	return t, nil
}

// listener returns the TLS configuration of the listener that block is for,
// nil when it has no certificate.
func (t *transportTLS) listener(setting string, block config.TLSListenerConfig, protocols ...string) *tls.Config {
	source, ok := t.sources[setting]
	if !ok {
		return nil
	}
	return source.Server(&tls.Config{MinVersion: block.MinVersionID(), ClientAuth: block.ClientAuthType(), NextProtos: protocols})
}

// follow takes over the files that change, until ctx ends. wait returns when
// the last reading of them has.
func (t *transportTLS) follow(ctx context.Context) (wait func()) {
	var reading sync.WaitGroup
	if len(t.sources) > 0 {
		reading.Go(func() {
			runEvery(ctx, certs.PollInterval, func() {
				for _, source := range t.sources {
					source.Reload()
				}
			})
		})
	}
	return reading.Wait
}

// certificateFiles returns the files that the listeners of this server take
// their certificates from. A stream that is not configured to listen needs
// none, even when there is a block for it.
func certificateFiles(cfg *config.Config) []certs.Files {
	blocks := cfg.TLS.Effective()
	var all []certs.Files
	for _, listener := range []struct {
		setting string
		listens bool
		block   config.TLSListenerConfig
	}{
		{settingTLSHTTP, true, blocks.HTTP},
		{settingTLSWorkerStream, strings.TrimSpace(cfg.WorkerStreamAddr) != "", blocks.WorkerStream},
		{settingTLSProducerStream, strings.TrimSpace(cfg.ProducerStreamAddr) != "", blocks.ProducerStream},
	} {
		if !listener.listens || !listener.block.Enabled() {
			continue
		}
		files := certs.Files{Setting: listener.setting, Cert: listener.block.CertFile, Key: listener.block.KeyFile}
		if listener.block.ClientAuthType() != tls.NoClientCert {
			files.CA = listener.block.ClientCAFile
		}
		all = append(all, files)
	}
	return all
}

// CheckCertificates reads the certificates that the listeners of cfg would
// use and returns what is wrong with them: a key that belongs to another
// certificate, a file that is no certificate. What need not be wrong where the
// server runs is a note and no error. A file may be missing because the
// configuration is checked on another machine, and a server starts with an
// expired certificate and takes a new one when it comes.
//
// It reads nothing when cfg.Validate has an error for the settings of TLS.
func CheckCertificates(cfg *config.Config) (notes []string, err error) {
	for setting := range refusedSettings(cfg) {
		if strings.HasPrefix(setting, "tls.") {
			return nil, nil
		}
	}
	var errs []error
	for _, files := range certificateFiles(cfg) {
		switch err := certs.Check(files); {
		case err == nil:
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission), certs.IsExpired(err):
			notes = append(notes, strings.Split(err.Error(), "\n")...)
		default:
			errs = append(errs, err)
		}
	}
	return notes, errors.Join(errs...)
}

// streamOptions are the options of a gRPC listener: how large a message may
// be and, unless security is nil, its certificate.
func streamOptions(declared limits.Limits, security *tls.Config) []grpc.ServerOption {
	options := []grpc.ServerOption{grpc.MaxRecvMsgSize(maxStreamMessageBytes(declared))}
	if security != nil {
		options = append(options, grpc.Creds(credentials.NewTLS(security)))
	}
	return options
}
