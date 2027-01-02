package process

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// The listeners, by the key of their block below tls.
const (
	httpListener     = "http"
	workerListener   = "workerStream"
	producerListener = "producerStream"
)

// tlsConfig is basic with all three listeners, each with a certificate:
// the API has a block of its own and the streams have the default one.
func tlsConfig(t *testing.T, block node.TLSListener) *node.Settings {
	t.Helper()
	cfg := basic(t)
	streams := node.Addresses(t, 2)
	cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = streams[0], streams[1]
	cfg.TLS.HTTP, cfg.TLS.Default = block, block
	return cfg
}

// caller is a client that remembers the certificate the server presented.
type caller struct {
	config *tls.Config
	seen   atomic.Pointer[x509.Certificate]
}

// newCaller returns a client that trusts servers. The certificate it presents,
// if any, it presents whatever the server asks for.
func newCaller(t *testing.T, servers *pki.CA, own *pki.Pair) *caller {
	t.Helper()
	c := &caller{}
	c.config = &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: servers.Pool(), ServerName: "localhost",
		VerifyConnection: func(state tls.ConnectionState) error {
			c.seen.Store(state.PeerCertificates[0])
			return nil
		},
	}
	if own != nil {
		certificate := own.TLS(t)
		c.config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &certificate, nil }
	}
	return c
}

// startTLS runs a server with these settings, and looks at it as this caller.
func startTLS(t *testing.T, cfg *node.Settings, as *caller) *running {
	t.Helper()
	r := prepare(t, cfg)
	r.Client = as.https(t)
	r.begin(t)
	return r
}

// reach opens a new connection to one listener and gets an answer from what
// is behind it.
func (c *caller) reach(t *testing.T, r *running, cfg *node.Settings, listener string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), runTimeout)
	defer cancel()
	switch listener {
	case httpListener:
		return c.reachHTTP(ctx, r)
	case workerListener:
		return c.reachWorkers(ctx, cfg.WorkerStreamAddr)
	default:
		return c.reachProducers(ctx, cfg.ProducerStreamAddr)
	}
}

// https returns a client for the API. Its connections close with the test.
func (c *caller) https(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: c.config, ForceAttemptHTTP2: true}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: runTimeout}
}

func (c *caller) reachHTTP(ctx context.Context, r *running) error {
	transport := &http.Transport{TLSClientConfig: c.config, ForceAttemptHTTP2: true}
	defer transport.CloseIdleConnections()
	status, body, err := get(ctx, &http.Client{Transport: transport}, "https://"+r.Address+"/livez")
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("GET /livez: status %d, body %s", status, body)
	}
	return err
}

func get(ctx context.Context, client *http.Client, url string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return 0, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}

func (c *caller) dial(addr string) (*grpc.ClientConn, error) {
	return grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(c.config)))
}

func (c *caller) reachWorkers(ctx context.Context, addr string) error {
	conn, err := c.dial(addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	stream, err := workerv1.NewWorkerStreamClient(conn).Stream(ctx)
	if err != nil {
		return err
	}
	// An error of Send is io.EOF, and Recv has the reason.
	_ = stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: workerToken}}})
	event, err := stream.Recv()
	if err == nil && event.GetHelloAck() == nil {
		err = fmt.Errorf("the worker was sent %v", event)
	}
	return err
}

func (c *caller) reachProducers(ctx context.Context, addr string) error {
	conn, err := c.dial(addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = helloProducer(ctx, conn)
	return err
}

func helloProducer(ctx context.Context, conn *grpc.ClientConn) (grpc.BidiStreamingClient[producerv1.ProducerEvent, producerv1.ServerEvent], error) {
	stream, err := producerv1.NewProducerStreamClient(conn).Stream(ctx)
	if err != nil {
		return nil, err
	}
	_ = stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: producerToken}}})
	event, err := stream.Recv()
	if err == nil && event.GetHelloAck() == nil {
		err = fmt.Errorf("the producer was sent %v", event)
	}
	return stream, err
}

// What clientAuth promises, on every listener: none asks for nothing, request
// refuses a certificate that does not hold, and require refuses a client
// without one. The certificate of the server and the ones of its clients come
// from different CAs, as they do when the first is a public one.
func TestWhichClientsAListenerLetsIn(t *testing.T) {
	t.Parallel()
	servers, clients, strangers := pki.NewCA(t, "servers"), pki.NewCA(t, "clients"), pki.NewCA(t, "strangers")
	files := pki.Write(t, t.TempDir(), servers.Issue(t, "codeq", pki.For(x509.ExtKeyUsageServerAuth)), clients)
	client, stranger := clients.Issue(t, "client", pki.For(x509.ExtKeyUsageClientAuth)), strangers.Issue(t, "stranger")
	callers := map[string]*pki.Pair{"without a certificate": nil, "with a certificate": &client, "with a certificate of another CA": &stranger}
	for auth, lets := range map[string][]string{
		"none":    {"without a certificate", "with a certificate", "with a certificate of another CA"},
		"request": {"without a certificate", "with a certificate"},
		"require": {"with a certificate"},
	} {
		t.Run(auth, func(t *testing.T) {
			block := node.TLSListener{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: auth}
			cfg := tlsConfig(t, block)
			r := startTLS(t, cfg, newCaller(t, servers, &client))
			for who, own := range callers {
				for _, listener := range []string{httpListener, workerListener, producerListener} {
					err := newCaller(t, servers, own).reach(t, r, cfg, listener)
					if want := slices.Contains(lets, who); (err == nil) != want {
						t.Errorf("%s: a client %s: %v; let in = %v, want %v", listener, who, err, err == nil, want)
					}
				}
			}
			r.Stop()
		})
	}
}

// The API answers over HTTP/2 when the client speaks it. A client that calls
// the port without TLS is told what is wrong, and one that speaks an older
// version of TLS than minVersion is refused.
func TestTheAPIOverTLS(t *testing.T) {
	t.Parallel()
	ca := pki.NewCA(t, "ca")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "codeq"), ca)
	cfg := tlsConfig(t, node.TLSListener{CertFile: files.Cert, KeyFile: files.Key, MinVersion: "1.3"})
	r := startTLS(t, cfg, newCaller(t, ca, nil))

	resp, err := newCaller(t, ca, nil).https(t).Get("https://" + r.Address + "/livez")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 || resp.TLS.Version != tls.VersionTLS13 {
		t.Errorf("GET /livez: status %d over %s and TLS version %x, want 200, HTTP/2 and TLS 1.3", resp.StatusCode, resp.Proto, resp.TLS.Version)
	}
	if status, body, err := tryCall(http.MethodGet, "http://"+r.Address+"/livez", "", ""); err != nil || status != http.StatusBadRequest || !strings.Contains(body, "HTTPS") {
		t.Errorf("plaintext on the TLS port: status %d, body %q, %v; want 400 and the reason", status, body, err)
	}

	old := newCaller(t, ca, nil)
	old.config.MaxVersion = tls.VersionTLS12
	for _, listener := range []string{httpListener, workerListener, producerListener} {
		if err := old.reach(t, r, cfg, listener); err == nil || !strings.Contains(err.Error(), "protocol version") {
			t.Errorf("%s: a client with TLS 1.2: %v, want it refused", listener, err)
		}
	}
}

// A certificate that is replaced on disk is the one new connections get, on
// every listener and without a restart. The ones that are open stay.
func TestACertificateIsReplacedWhileTheServerRuns(t *testing.T) {
	t.Parallel()
	ca, dir := pki.NewCA(t, "ca"), t.TempDir()
	files := pki.Write(t, dir, ca.Issue(t, "first"), ca)
	cfg := tlsConfig(t, node.TLSListener{CertFile: files.Cert, KeyFile: files.Key})
	r := startTLS(t, cfg, newCaller(t, ca, nil))
	before := newCaller(t, ca, nil)
	api := before.https(t)
	metrics := func() string {
		t.Helper()
		status, body, err := get(t.Context(), api, "https://"+r.Address+"/metrics")
		if err != nil || status != http.StatusOK {
			t.Fatalf("GET /metrics: status %d, %v", status, err)
		}
		return body
	}
	conn, err := before.dial(cfg.ProducerStreamAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stream, err := helloProducer(t.Context(), conn)
	if err != nil {
		t.Fatal(err)
	}

	until := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	// A number has several forms in the text of the metrics, and all of them are right.
	isIn := func(text, listener string) bool {
		for line := range strings.Lines(text) {
			if number, found := strings.CutPrefix(line, `codeq_tls_certificate_expiry_timestamp_seconds{setting="tls.`+listener+`.certFile"} `); found {
				at, err := strconv.ParseFloat(strings.TrimSpace(number), 64)
				return err == nil && at == float64(until.Unix())
			}
		}
		return false
	}
	pki.Write(t, dir, ca.Issue(t, "second", pki.Valid(time.Now().Add(-time.Hour), until)), ca)
	for _, listener := range []string{httpListener, workerListener, producerListener} {
		wait.Until(t, runTimeout, "the new certificate of "+listener+" in the metrics", func() bool { return isIn(metrics(), listener) })
		after := newCaller(t, ca, nil)
		if err := after.reach(t, r, cfg, listener); err != nil || after.seen.Load().Subject.CommonName != "second" {
			t.Errorf("%s presents %v (%v), want the new certificate", listener, after.seen.Load(), err)
		}
	}
	if name := before.seen.Load().Subject.CommonName; name != "first" {
		t.Errorf("the open connections were made with %q, want the first certificate", name)
	}
	task := &producerv1.CreateTask{Seq: 7, Command: "RENDER", Payload: []byte(`{}`)}
	if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: task}}); err != nil {
		t.Fatalf("send on the open stream: %v", err)
	}
	if event, err := stream.Recv(); err != nil || event.GetCreateAck().GetTaskId() == "" {
		t.Errorf("the open stream answered %v, %v; want the ack of the task", event, err)
	}
}

// A certificate that cannot be used stops the start before a store is opened,
// and every file that is wrong is named with its setting.
func TestACertificateThatCannotBeUsedStopsTheStart(t *testing.T) {
	t.Parallel()
	ca := pki.NewCA(t, "ca")
	files := pki.Write(t, t.TempDir(), pki.Pair{Cert: ca.Issue(t, "a").Cert, Key: ca.Issue(t, "b").Key}, ca)
	cfg := tlsConfig(t, node.TLSListener{CertFile: files.Cert, KeyFile: files.Key})
	cfg.TLS.Default.CertFile = filepath.Join(t.TempDir(), "missing.crt")
	said := refused(t, cfg)
	for setting, file := range map[string]string{
		"tls.http.certFile: ":           files.Cert + " with the key " + files.Key + ": ",
		"tls.workerStream.certFile: ":   cfg.TLS.Default.CertFile,
		"tls.producerStream.certFile: ": cfg.TLS.Default.CertFile,
	} {
		_, rest, named := strings.Cut(said, setting)
		if line, _, _ := strings.Cut(rest, "\n"); !named || !strings.Contains(line, file) {
			t.Errorf("the server says %s, want a line with %q and then %q", said, setting, file)
		}
	}
	expectNotOpened(t, suite.PathOf(t, cfg))

	// Nobody listens on the streams now, so nothing is wrong with them.
	cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = "", ""
	good := pki.Write(t, t.TempDir(), ca.Issue(t, "codeq"), ca)
	cfg.TLS.HTTP.CertFile, cfg.TLS.HTTP.KeyFile = good.Cert, good.Key
	startTLS(t, cfg, newCaller(t, ca, nil))
}

// The certificates are read where the configuration is checked, which often is
// a machine that does not have them.
func TestValidateReadsTheCertificates(t *testing.T) {
	t.Parallel()
	ca := pki.NewCA(t, "ca")
	block := func(pair pki.Pair) node.TLSListener {
		files := pki.Write(t, t.TempDir(), pair, ca)
		return node.TLSListener{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA, ClientAuth: "request"}
	}
	good := block(ca.Issue(t, "codeq"))
	if _, stderr, status := validate(t, tlsConfig(t, good)); status != 0 || stderr != "" {
		t.Errorf("certificates that hold: exit status %d, errors:\n%s", status, stderr)
	}

	cfg := tlsConfig(t, good)
	cfg.TLS.HTTP.KeyFile += ".missing"
	cfg.TLS.Default = block(ca.Issue(t, "codeq", pki.Valid(time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour))))
	stdout, stderr, status := validate(t, cfg)
	lines := strings.Split(stderr, "\n")
	for i, want := range []struct{ setting, file string }{
		{"[WARN] tls.http.keyFile: ", cfg.TLS.HTTP.KeyFile},
		{"[WARN] tls.workerStream.certFile: ", cfg.TLS.Default.CertFile},
		{"[WARN] tls.producerStream.certFile: ", cfg.TLS.Default.CertFile},
	} {
		if status != 0 || len(lines) != 4 || !strings.HasPrefix(lines[i], want.setting) || !strings.Contains(lines[i], want.file) {
			t.Fatalf("a missing file and an expired certificate: exit status %d, errors:\n%s\nwant 0 and a line %q with %s", status, stderr, want.setting, want.file)
		}
	}
	if got := settings(t, stdout)["tls"].(map[string]any)["workerStream"].(map[string]any)["certFile"]; got != cfg.TLS.Default.CertFile {
		t.Errorf("tls.workerStream.certFile = %v, want the default", got)
	}

	cfg = tlsConfig(t, good)
	cfg.TLS.HTTP, cfg.LogLevel = block(pki.Pair{Cert: ca.Issue(t, "a").Cert, Key: ca.Issue(t, "b").Key}), "verbose"
	stdout, stderr, status = validate(t, cfg)
	if status != 1 || stdout != "" || !strings.HasPrefix(stderr, "[ERROR] logLevel ") || !strings.Contains(stderr, "\n[ERROR] tls.http.certFile: ") {
		t.Errorf("a key of another certificate: exit status %d, output %q, errors:\n%s\nwant 1 and both errors", status, stdout, stderr)
	}

	// The settings are wrong, so what the files hold can wait.
	cfg.TLS.HTTP.ClientAuth = "maybe"
	if _, stderr, status = validate(t, cfg); status != 1 || strings.Contains(stderr, "tls.http.certFile") {
		t.Errorf("exit status %d, errors:\n%s\nwant the one of the setting and none of the files", status, stderr)
	}
}
