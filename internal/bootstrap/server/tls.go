package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	"github.com/osvaldoandrade/codeq/internal/certs"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The parts of the configuration that name certificates, which is how the log,
// the metrics and the errors call them.
const (
	settingTLSHTTP           = "tls.http"
	settingTLSWorkerStream   = "tls.workerStream"
	settingTLSProducerStream = "tls.producerStream"
	settingTLSRaft           = "tls.raft"
	settingPeerHTTPCA        = "raft.peerHTTPCAFile"
)

// reloadInterval is how often the server looks for new certificates. Tests
// shorten it.
var reloadInterval = certs.PollInterval

// transportTLS holds the certificates of the server (ADR 0022).
type transportTLS struct {
	// sources has the files by their setting.
	sources map[string]*certs.Source
	// http, workerStream and producerStream are the listeners. One that is nil
	// speaks plaintext.
	http, workerStream, producerStream *tls.Config
	// raft is for both ends of the connections between nodes, nil when they
	// speak plaintext.
	raft *raftpkg.Security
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
	t.raft = t.raftSecurity(blocks.Raft, logger)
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

// raftSecurity returns the TLS of the Raft port, nil when tls.raft.mode is off.
func (t *transportTLS) raftSecurity(block config.TLSRaftConfig, logger *slog.Logger) *raftpkg.Security {
	source, ok := t.sources[settingTLSRaft]
	if !ok {
		return nil
	}
	permissive := block.Mode == config.RaftTLSPermissive
	accept, dial := source.Nodes(block.MinVersionID())
	return &raftpkg.Security{
		Accept: accept, Dial: dial,
		AcceptPlaintext: permissive,
		DialPlaintext:   permissive && !block.DialTLS,
		Logger:          logger,
	}
}

// dialPeers returns how the clients inside the server connect to the HTTP
// listeners of the other nodes: all of them trust the CA of
// raft.peerHTTPCAFile, or the ones of the system without it, and present the
// certificate of this node's own HTTP listener where one is asked for. The
// timeout is for the connection and the handshake together.
func (t *transportTLS) dialPeers(timeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &certs.Dialer{CA: t.sources[settingPeerHTTPCA], Own: t.sources[settingTLSHTTP], Timeout: timeout}
	// The nodes are configured alike: what this one requires, the others do.
	dialer.Required = t.http != nil && t.http.ClientAuth == tls.RequireAndVerifyClientCert
	return dialer.DialTLS
}

// follow takes over the files that change, until ctx ends. wait returns when
// the last reading of them has.
func (t *transportTLS) follow(ctx context.Context) (wait func()) {
	var reading sync.WaitGroup
	if len(t.sources) > 0 {
		reading.Go(func() {
			runEvery(ctx, reloadInterval, func() {
				for _, source := range t.sources {
					source.Reload()
				}
			})
		})
	}
	return reading.Wait
}

// certificateFiles returns the files of certificates that this server needs. A
// listener that is not configured to listen needs none, even when there is a
// block for it.
func certificateFiles(cfg *config.Config) []certs.Files {
	return append(listenerFiles(cfg), clusterFiles(cfg)...)
}

// listenerFiles returns the files of the listeners for clients.
func listenerFiles(cfg *config.Config) []certs.Files {
	blocks := cfg.TLS.Effective()
	var all []certs.Files
	for _, listener := range []struct {
		setting string
		listens bool
		block   config.TLSListenerConfig
		uses    []x509.ExtKeyUsage
	}{
		{settingTLSHTTP, true, blocks.HTTP, shownToPeers(cfg, blocks.HTTP)},
		{settingTLSWorkerStream, strings.TrimSpace(cfg.WorkerStreamAddr) != "", blocks.WorkerStream, nil},
		{settingTLSProducerStream, strings.TrimSpace(cfg.ProducerStreamAddr) != "", blocks.ProducerStream, nil},
	} {
		if !listener.listens || !listener.block.Enabled() {
			continue
		}
		files := certs.Files{Setting: listener.setting, Cert: listener.block.CertFile, Key: listener.block.KeyFile, Uses: listener.uses}
		if listener.block.ClientAuthType() != tls.NoClientCert {
			files.CA = listener.block.ClientCAFile
		}
		all = append(all, files)
	}
	return all
}

// shownToPeers returns what the certificate of the HTTP listener has to be
// good for besides its listener. The clients inside the server present it to
// the other nodes, and one that they refuse would show in the first write that
// is forwarded, long after the start.
func shownToPeers(cfg *config.Config, http config.TLSListenerConfig) []x509.ExtKeyUsage {
	if !cfg.Raft.Enabled || http.ClientAuthType() != tls.RequireAndVerifyClientCert {
		return nil
	}
	for id, addr := range cfg.Raft.PeerHTTPAddrs {
		if id != cfg.Raft.SelfID && strings.HasPrefix(strings.ToLower(addr), "https://") {
			return []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
	}
	return nil
}

// clusterFiles returns the files a node needs as the member of a cluster: the
// certificate of its Raft port, and the CA of the HTTP listeners of its peers.
func clusterFiles(cfg *config.Config) []certs.Files {
	if !cfg.Raft.Enabled {
		return nil
	}
	var all []certs.Files
	if raft := cfg.TLS.Effective().Raft; raft.Mode != config.RaftTLSOff {
		all = append(all, certs.Files{
			Setting: settingTLSRaft, Cert: raft.CertFile, Key: raft.KeyFile, CA: raft.ClientCAFile,
			// A node shows its certificate to the peers that connect to it and
			// to the ones it connects to.
			Uses: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		})
	}
	if ca := cfg.Raft.PeerHTTPCAFile; ca != "" {
		all = append(all, certs.Files{Setting: settingPeerHTTPCA, CA: ca})
	}
	return all
}

// warnOpenRaft logs a warning at every start while the Raft port takes peers
// that show no certificate: with plaintext on an address that other machines
// may reach, unless the operator has said that this is meant, and in the
// permissive mode that a cluster passes through on its way to TLS.
func warnOpenRaft(logger *slog.Logger, cfg *config.Config) {
	if !cfg.Raft.Enabled {
		return
	}
	switch cfg.TLS.Effective().Raft.Mode {
	case config.RaftTLSOff:
		if !cfg.Raft.AllowInsecure && !onLoopback(cfg.Raft.BindAddr) {
			logger.Warn("Raft listens off loopback without TLS: nothing encrypts what it replicates, and nothing identifies a peer. "+
				"From v0.9.0 the server refuses to start like this. Give the nodes certificates (docs/security/transport.md), "+
				"or set raft.allowInsecure: true where something else protects the port",
				"event", "codeq_raft_plaintext", "setting", "raft.allowInsecure", "bindAddr", cfg.Raft.BindAddr)
		}
	case config.RaftTLSPermissive:
		logger.Warn("tls.raft.mode is permissive: this node still takes peers without a certificate. "+
			"Set it to strict once every node runs with tls.raft.dialTLS: true",
			"event", "codeq_raft_tls_permissive", "setting", "tls.raft.mode")
	}
}

// onLoopback reports whether only this machine can reach a listener at addr.
// A name other than localhost can resolve to anything, so it counts as
// reachable.
func onLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback() || strings.EqualFold(host, "localhost")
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

// streamOptions are the options of a gRPC listener: how large a message may be,
// the limits of a connection and, unless security is nil, its certificate.
func streamOptions(declared limits.Limits, security *tls.Config) []grpc.ServerOption {
	options := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxStreamMessageBytes(declared)),
		grpc.MaxConcurrentStreams(maxStreamsPerConnection),
		grpc.ConnectionTimeout(connectTimeout),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: silenceTimeout, Timeout: answerTimeout}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: minPingInterval}),
	}
	if security != nil {
		options = append(options, grpc.Creds(credentials.NewTLS(security)))
	}
	return options
}
