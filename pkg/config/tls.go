package config

import (
	"cmp"
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// TLSConfig gives the listeners their certificates (ADR 0022 and
// docs/security/transport.md). A listener without one speaks plaintext, so
// TLS can also end in a proxy or in a service mesh. The server reads the files
// again when they change.
type TLSConfig struct {
	// Default is for every listener whose own block is empty. A block that has
	// a setting replaces it as a whole: nothing is taken from both.
	Default TLSListenerConfig `yaml:"default"`
	// HTTP is the listener of the API at port.
	HTTP TLSListenerConfig `yaml:"http"`
	// WorkerStream and ProducerStream are the gRPC listeners at
	// workerStreamAddr and producerStreamAddr.
	WorkerStream   TLSListenerConfig `yaml:"workerStream"`
	ProducerStream TLSListenerConfig `yaml:"producerStream"`
	// Raft is the listener at raft.bindAddr and the connections this node
	// opens to the ones of its peers.
	Raft TLSRaftConfig `yaml:"raft"`
}

// TLSListenerConfig is the certificate of one listener and what it asks of
// its clients. The variables are TLS_, the listener and the setting, such as
// TLS_WORKER_STREAM_CERT_FILE.
type TLSListenerConfig struct {
	// CertFile and KeyFile are PEM files: the certificate, followed by the
	// intermediate ones if there are any, and its private key.
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
	// ClientCAFile holds the certificates of the CAs that a client certificate
	// has to chain to, in PEM.
	ClientCAFile string `yaml:"clientCAFile"`
	// ClientAuth is none, request or require: do not ask for a client
	// certificate, verify the one of a client that has one, or refuse the
	// connection without one.
	ClientAuth string `yaml:"clientAuth"`
	// MinVersion is the lowest TLS version accepted, 1.2 (default) or 1.3.
	MinVersion string `yaml:"minVersion"`
}

// TLSRaftConfig is the TLS of the Raft port. It is always mutual: both ends
// of a connection present a certificate that chains to ClientCAFile, and that
// is all it takes to be a peer.
type TLSRaftConfig struct {
	TLSListenerConfig `yaml:",inline"`
	// Mode is off (default), permissive or strict. Permissive accepts
	// plaintext and TLS, for the time it takes to move a running cluster from
	// one to the other. Env TLS_RAFT_MODE.
	Mode string `yaml:"mode"`
	// DialTLS makes a permissive node open its connections with TLS. It is for
	// when every peer is permissive. Env TLS_RAFT_DIAL_TLS.
	DialTLS bool `yaml:"dialTLS"`
}

// The values tls.raft.mode takes.
const (
	RaftTLSOff        = "off"
	RaftTLSPermissive = "permissive"
	RaftTLSStrict     = "strict"
)

// The values clientAuth takes.
const (
	clientAuthNone    = "none"
	clientAuthRequest = "request"
	clientAuthRequire = "require"
)

// The values minVersion takes.
const (
	tlsVersion12 = "1.2"
	tlsVersion13 = "1.3"
)

// Enabled reports whether the listener has a certificate.
func (l TLSListenerConfig) Enabled() bool { return l.CertFile != "" }

// ClientAuthType returns ClientAuth as crypto/tls has it.
func (l TLSListenerConfig) ClientAuthType() tls.ClientAuthType {
	switch normalizeWord(l.ClientAuth) {
	case clientAuthRequest:
		return tls.VerifyClientCertIfGiven
	case clientAuthRequire:
		return tls.RequireAndVerifyClientCert
	default:
		return tls.NoClientCert
	}
}

// MinVersionID returns MinVersion as crypto/tls has it.
func (l TLSListenerConfig) MinVersionID() uint16 {
	if strings.TrimSpace(l.MinVersion) == tlsVersion13 {
		return tls.VersionTLS13
	}
	return tls.VersionTLS12
}

// Effective returns what the listeners run with: the default block in the
// place of every empty one, and the defaults of the settings that a block with
// a certificate leaves out. Raft always requires a certificate of its peers,
// whatever the default block asks of other clients.
func (t TLSConfig) Effective() TLSConfig {
	raft := t.Raft
	raft.Mode = cmp.Or(normalizeWord(raft.Mode), RaftTLSOff)
	raft.TLSListenerConfig = cmp.Or(raft.TLSListenerConfig, t.Default)
	if raft.Enabled() {
		raft.ClientAuth = clientAuthRequire
	}
	raft.TLSListenerConfig = raft.withDefaults()
	return TLSConfig{
		Default:        t.Default.withDefaults(),
		HTTP:           cmp.Or(t.HTTP, t.Default).withDefaults(),
		WorkerStream:   cmp.Or(t.WorkerStream, t.Default).withDefaults(),
		ProducerStream: cmp.Or(t.ProducerStream, t.Default).withDefaults(),
		Raft:           raft,
	}
}

func (l TLSListenerConfig) withDefaults() TLSListenerConfig {
	if !l.Enabled() {
		return l
	}
	l.ClientAuth = cmp.Or(normalizeWord(l.ClientAuth), clientAuthNone)
	l.MinVersion = cmp.Or(strings.TrimSpace(l.MinVersion), tlsVersion12)
	return l
}

// applyTLSEnv reads the overrides of the certificates.
func applyTLSEnv(env *environment, c *Config) {
	t := &c.TLS
	for _, block := range []struct {
		prefix string
		l      *TLSListenerConfig
	}{
		{"TLS_DEFAULT", &t.Default},
		{"TLS_HTTP", &t.HTTP},
		{"TLS_WORKER_STREAM", &t.WorkerStream},
		{"TLS_PRODUCER_STREAM", &t.ProducerStream},
		{"TLS_RAFT", &t.Raft.TLSListenerConfig},
	} {
		env.text(&block.l.CertFile, block.prefix+"_CERT_FILE")
		env.text(&block.l.KeyFile, block.prefix+"_KEY_FILE")
		env.text(&block.l.ClientCAFile, block.prefix+"_CLIENT_CA_FILE")
		env.text(&block.l.ClientAuth, block.prefix+"_CLIENT_AUTH")
		env.text(&block.l.MinVersion, block.prefix+"_MIN_VERSION")
	}
	env.text(&t.Raft.Mode, "TLS_RAFT_MODE")
	env.boolean(&t.Raft.DialTLS, "TLS_RAFT_DIAL_TLS")
}

const (
	keyTLSRaft           = "tls.raft"
	keyTLSRaftMode       = keyTLSRaft + ".mode"
	keyRaftAllowInsecure = "raft.allowInsecure"
)

// validateTLS checks the settings and not the files they name: a
// configuration can be checked where its certificates are not. The server
// reads the files when it starts.
func validateTLS(c *Config) []error {
	var errs []error
	for _, block := range []struct {
		key string
		l   TLSListenerConfig
	}{
		{"tls.default", c.TLS.Default},
		{"tls.http", c.TLS.HTTP},
		{"tls.workerStream", c.TLS.WorkerStream},
		{"tls.producerStream", c.TLS.ProducerStream},
	} {
		errs = append(errs, validateTLSBlock(block.key, block.l)...)
		errs = append(errs, validateClientAuth(block.key, block.l)...)
	}
	errs = append(errs, validateTLSBlock(keyTLSRaft, c.TLS.Raft.TLSListenerConfig)...)
	errs = append(errs, validateRaftTLS(c)...)
	return append(errs, validateOwnPeerURL(c)...)
}

// validateTLSBlock checks what the block of any listener needs: a certificate
// with its key once anything is set, and a TLS version that exists. Without
// the first rule tls.http.minVersion on its own would take the place of
// tls.default and turn TLS off.
func validateTLSBlock(key string, l TLSListenerConfig) []error {
	if l == (TLSListenerConfig{}) {
		return nil
	}
	var errs []error
	for _, file := range []struct{ setting, path string }{{".certFile", l.CertFile}, {".keyFile", l.KeyFile}} {
		if strings.TrimSpace(file.path) == "" {
			errs = append(errs, &ValueError{Key: key + file.setting, Problem: "is required: a block with any setting needs a certificate and its key, and takes nothing from tls.default"})
		}
	}
	switch strings.TrimSpace(l.MinVersion) {
	case "", tlsVersion12, tlsVersion13:
	default:
		errs = append(errs, &ValueError{Key: key + ".minVersion", Problem: fmt.Sprintf("%q is not 1.2 or 1.3", l.MinVersion)})
	}
	return errs
}

// validateClientAuth checks what a listener asks of its clients. A CA without
// clientAuth is refused, because the client certificates would look checked
// and would not be.
func validateClientAuth(key string, l TLSListenerConfig) []error {
	setting := key + ".clientAuth"
	switch normalizeWord(l.ClientAuth) {
	case "":
		if l.ClientCAFile != "" {
			return []error{&ValueError{Key: setting, Problem: "is required with clientCAFile: none, request or require"}}
		}
	case clientAuthNone:
	case clientAuthRequest, clientAuthRequire:
		if l.ClientCAFile == "" {
			return []error{&ValueError{Key: key + ".clientCAFile", Problem: "is required when clientAuth is " + normalizeWord(l.ClientAuth)}}
		}
	default:
		return []error{&ValueError{Key: setting, Problem: fmt.Sprintf("%q is not none, request or require", l.ClientAuth)}}
	}
	return nil
}

// validateRaftTLS checks what is particular to the Raft port.
func validateRaftTLS(c *Config) []error {
	own := c.TLS.Raft
	var errs []error
	if auth := normalizeWord(own.ClientAuth); auth != "" && auth != clientAuthRequire {
		errs = append(errs, &ValueError{Key: keyTLSRaft + ".clientAuth", Problem: fmt.Sprintf("is %q, and Raft always requires the certificate of a peer; leave it out", own.ClientAuth)})
	}
	mode := normalizeWord(own.Mode)
	switch mode {
	case RaftTLSPermissive, RaftTLSStrict:
		return append(errs, raftNeedsCertificate(c, mode)...)
	case "":
		if own.TLSListenerConfig != (TLSListenerConfig{}) {
			return append(errs, &ValueError{Key: keyTLSRaftMode, Problem: "is required with the other settings of the block: off, permissive or strict"})
		}
	case RaftTLSOff:
	default:
		return append(errs, &ValueError{Key: keyTLSRaftMode, Problem: fmt.Sprintf("%q is not off, permissive or strict", own.Mode)})
	}
	if own.DialTLS {
		errs = append(errs, &ValueError{Key: keyTLSRaft + ".dialTLS", Problem: "needs tls.raft.mode: permissive"})
	}
	return append(errs, validatePlaintextRaft(c)...)
}

// validatePlaintextRaft refuses a Raft port that speaks plaintext on an address
// that other machines may reach, unless the operator has said that this is
// meant: nothing encrypts what the nodes replicate there, and whoever reaches
// the port can be a peer. It is for a cluster whose tls.raft.mode is off. The
// permissive mode takes plaintext too, for as long as a cluster needs to move
// to TLS, and the server warns about it at every start.
//
// An address that no server can listen on has an error of its own.
func validatePlaintextRaft(c *Config) []error {
	addr := c.Raft.BindAddr
	if !c.Raft.Enabled || c.Raft.AllowInsecure || strings.TrimSpace(addr) == "" || listenerProblem(addr) != "" || onLoopback(addr) {
		return nil
	}
	return []error{&ValueError{Key: keyRaftAllowInsecure, Problem: fmt.Sprintf("is not true, and Raft would listen without TLS at raft.bindAddr %q, which is off loopback: "+
		"nothing encrypts what it replicates there, and nothing identifies a peer. "+
		"Give the nodes certificates (tls.raft, see docs/security/transport.md), "+
		"or set raft.allowInsecure: true where something else protects the port", addr)}}
}

// onLoopback reports whether only this machine can reach a listener at addr.
// A name other than localhost can resolve to anything, so it counts as
// reachable.
func onLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback() || strings.EqualFold(host, "localhost")
}

// raftNeedsCertificate checks that the block Raft takes its files from, its
// own or the default, has all of them.
func raftNeedsCertificate(c *Config, mode string) []error {
	var errs []error
	block := c.TLS.Effective().Raft
	if !block.Enabled() && c.TLS.Raft.TLSListenerConfig == (TLSListenerConfig{}) {
		errs = append(errs, &ValueError{Key: keyTLSRaft + ".certFile", Problem: fmt.Sprintf("is required when tls.raft.mode is %s and tls.default has no certificate", mode)})
	}
	if block.ClientCAFile == "" {
		errs = append(errs, &ValueError{Key: keyTLSRaft + ".clientCAFile", Problem: fmt.Sprintf("is required when tls.raft.mode is %s: it says which certificates belong to the cluster", mode)})
	}
	return errs
}

// validateOwnPeerURL checks the entry of this node in raft.peerHTTPAddrs, the
// URL its peers send writes to. The listener answers a plaintext request with
// a 400 once it has a certificate, and a peer would hand that to its client.
func validateOwnPeerURL(c *Config) []error {
	own := c.Raft.PeerHTTPAddrs[c.Raft.SelfID]
	if !c.Raft.Enabled || !c.TLS.Effective().HTTP.Enabled() || !strings.HasPrefix(strings.ToLower(own), "http://") {
		return nil
	}
	return []error{&ValueError{
		Key:     fmt.Sprintf("raft.peerHTTPAddrs[%s]", c.Raft.SelfID),
		Problem: "has to be an https:// URL: the HTTP listener of this node has a certificate",
	}}
}
