package certs

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
)

const setting = "tls.test"

// both is what the certificate of a Raft node has to be good for.
var both = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}

// node is a Source with the files it reads, a clock a test can move and what
// it logs.
type node struct {
	*Source
	ca    *pki.CA
	files Files
	dir   string
	clock time.Time
	log   bytes.Buffer
}

// newNode returns a node with a certificate of ca called name. The files are
// the ones of a Raft node, the kind with the most rules.
func newNode(t *testing.T, ca *pki.CA, name string, changes ...pki.Change) *node {
	t.Helper()
	n := &node{ca: ca, dir: t.TempDir(), clock: time.Now()}
	files := pki.Write(t, n.dir, ca.Issue(t, name, changes...), ca)
	n.files = Files{Setting: setting, Cert: files.Cert, Key: files.Key, CA: files.CA, Uses: both}
	source, err := open(n.files, slog.New(slog.NewJSONHandler(&n.log, nil)), func() time.Time { return n.clock })
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	n.Source = source
	if first, _ := n.log.ReadString('\n'); !strings.Contains(first, `"event":"codeq_certificate_loaded"`) || !strings.Contains(first, "CN="+name) {
		t.Errorf("the first line of the log is %q, want the certificate that was loaded", first)
	}
	return n
}

// renew puts a new certificate called name on disk.
func (n *node) renew(t *testing.T, name string, changes ...pki.Change) {
	t.Helper()
	pki.Write(t, n.dir, n.ca.Issue(t, name, changes...), n.ca)
}

// events returns the events of the lines logged since the last call.
func (n *node) events(t *testing.T) []string {
	t.Helper()
	var events []string
	for line := range strings.Lines(n.log.String()) {
		var entry struct {
			Event   string `json:"event"`
			Setting string `json:"setting"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if !strings.HasPrefix(entry.Setting, setting) {
			t.Errorf("log line %q does not name the setting", line)
		}
		events = append(events, entry.Event)
	}
	n.log.Reset()
	return events
}

func expectEvents(t *testing.T, n *node, want ...string) {
	t.Helper()
	if got := n.events(t); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("logged %v, want %v", got, want)
	}
}

// server and peer are the two ends of a Raft connection.
func (n *node) server() *tls.Config {
	accept, _ := n.Nodes(tls.VersionTLS12)
	return accept
}

func (n *node) peer() *tls.Config {
	_, dial := n.Nodes(tls.VersionTLS12)
	return dial
}

// connect makes one connection and sends one byte over it, which a client
// gets only when the server took its certificate. It returns the name on the
// certificate of the server and the error of each end.
func connect(t *testing.T, server, client *tls.Config) (name string, serverErr, clientErr error) {
	t.Helper()
	left, right := loopback(t)
	served := make(chan error, 1)
	go func() {
		_, err := tls.Server(left, server).Write([]byte("k")) // completes the handshake first
		served <- err
	}()
	conn := tls.Client(right, client)
	if _, clientErr = conn.Read(make([]byte, 1)); clientErr != nil {
		_ = right.Close()
	}
	serverErr = <-served
	if state := conn.ConnectionState(); len(state.PeerCertificates) > 0 {
		name = state.PeerCertificates[0].Subject.CommonName
	}
	return name, serverErr, clientErr
}

// loopback returns the two ends of a TCP connection.
func loopback(t *testing.T) (accepted, dialed net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if dialed, err = net.Dial("tcp", listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if accepted, err = listener.Accept(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = accepted.Close(), dialed.Close() })
	return accepted, dialed
}

func expectConnected(t *testing.T, server, client *tls.Config, want string) {
	t.Helper()
	name, serverErr, clientErr := connect(t, server, client)
	if serverErr != nil || clientErr != nil || name != want {
		t.Errorf("connected to %q (server: %v, client: %v), want %s", name, serverErr, clientErr, want)
	}
}

// metric returns the value of a metric for a value of its setting label, and
// of its outcome label if there is one.
func metric(t *testing.T, name, setting, outcome string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, m := range family.GetMetric() {
			labels := make(map[string]string)
			for _, label := range m.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["setting"] == setting && labels["outcome"] == outcome {
				return m.GetGauge().GetValue() + m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func reloads(t *testing.T, outcome string) float64 {
	t.Helper()
	return metric(t, "codeq_tls_reloads_total", setting, outcome)
}

func TestFilesThatCannotBeUsed(t *testing.T) {
	cluster, stranger := pki.NewCA(t, "cluster"), pki.NewCA(t, "stranger")
	pair := cluster.Issue(t, "node")
	for name, tc := range map[string]struct {
		pair pki.Pair
		cas  []*pki.CA
		// change alters what was written.
		change func(files *Files)
		// file is the one the error has to name.
		file func(files Files) string
		want string
	}{
		"no certificate file": {pair, []*pki.CA{cluster}, func(f *Files) { f.Cert += ".missing" }, func(f Files) string { return f.Cert }, "no such file"},
		"no key file":         {pair, []*pki.CA{cluster}, func(f *Files) { f.Key += ".missing" }, func(f Files) string { return f.Key }, "no such file"},
		"no CA file":          {pair, []*pki.CA{cluster}, func(f *Files) { f.CA += ".missing" }, func(f Files) string { return f.CA }, "no such file"},
		"not a certificate":   {pki.Pair{Cert: []byte("hello"), Key: pair.Key}, []*pki.CA{cluster}, nil, func(f Files) string { return f.Cert }, "PEM"},
		"another key":         {pki.Pair{Cert: pair.Cert, Key: cluster.Issue(t, "node").Key}, []*pki.CA{cluster}, nil, func(f Files) string { return f.Key }, "does not match"},
		"broken intermediate": {pki.Pair{Cert: append(bytes.Clone(pair.Cert), "-----BEGIN CERTIFICATE-----\naGVsbG8=\n-----END CERTIFICATE-----\n"...), Key: pair.Key}, []*pki.CA{cluster}, nil, func(f Files) string { return f.Cert }, "x509"},
		"no CA in the file":   {pair, nil, nil, func(f Files) string { return f.CA }, "holds no certificate"},
		"a broken CA":         {pair, nil, func(f *Files) { broken(t, f.CA) }, func(f Files) string { return f.CA }, "x509"},
		"another CA":          {pair, []*pki.CA{stranger}, nil, func(f Files) string { return f.CA }, "unknown authority"},
		"for servers only":    {cluster.Issue(t, "node", pki.For(x509.ExtKeyUsageServerAuth)), []*pki.CA{cluster}, nil, func(f Files) string { return f.Cert }, "as the certificate of a client"},
		"for clients only":    {cluster.Issue(t, "node", pki.For(x509.ExtKeyUsageClientAuth)), []*pki.CA{cluster}, nil, func(f Files) string { return f.Cert }, "as the certificate of a server"},
		"expired and strange": {stranger.Issue(t, "node", expired), []*pki.CA{cluster}, nil, func(f Files) string { return f.CA }, "unknown authority"},
	} {
		t.Run(name, func(t *testing.T) {
			written := pki.Write(t, t.TempDir(), tc.pair, tc.cas...)
			files := Files{Setting: setting, Cert: written.Cert, Key: written.Key, CA: written.CA, Uses: both}
			if tc.change != nil {
				tc.change(&files)
			}
			_, err := Open(files, slog.New(slog.DiscardHandler))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.file(files)) || !strings.HasPrefix(err.Error(), setting+".") {
				t.Errorf("Open = %v, want an error of %s with %q that names %s", err, setting, tc.want, tc.file(files))
			}
			if checked := Check(files); checked == nil || checked.Error() != err.Error() {
				t.Errorf("Check = %v, want what Open says: %v", checked, err)
			}
			if IsExpired(err) {
				t.Errorf("%v counts as expired", err)
			}
		})
	}

	// Every missing file is reported at once, under the key it is set with.
	err := Check(Files{Setting: setting, Cert: "a.crt", Key: "a.key", CA: "ca.crt"})
	for _, line := range []string{"tls.test.certFile: open a.crt: ", "tls.test.keyFile: open a.key: ", "tls.test.clientCAFile: open ca.crt: "} {
		if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), line) {
			t.Errorf("Check = %v, want a line %q", err, line)
		}
	}
	if err := Check(Files{Setting: "raft.peerHTTPCAFile", CA: "ca.crt"}); err == nil || !strings.HasPrefix(err.Error(), "raft.peerHTTPCAFile: open ca.crt: ") {
		t.Errorf("Check of a CA on its own = %v, want its key", err)
	}
}

func broken(t *testing.T, path string) {
	t.Helper()
	pki.Replace(t, path, []byte("-----BEGIN CERTIFICATE-----\naGVsbG8=\n-----END CERTIFICATE-----\n"))
}

func expired(c *x509.Certificate) {
	c.NotBefore, c.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
}

// A listener takes a certificate from anywhere, a public CA included, and a
// client that checks others needs none.
func TestACertificateThatNoPeerChecksComesFromAnywhere(t *testing.T) {
	public, clients := pki.NewCA(t, "public"), pki.NewCA(t, "clients")
	files := pki.Write(t, t.TempDir(), public.Issue(t, "api", pki.For(x509.ExtKeyUsageServerAuth)), clients)
	listener, err := Open(Files{Setting: setting, Cert: files.Cert, Key: files.Key, CA: files.CA}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("a listener with a certificate of another CA: %v", err)
	}
	client := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: public.Pool(), ServerName: "localhost"}
	expectConnected(t, listener.Server(&tls.Config{MinVersion: tls.VersionTLS12}), client, "api")

	if _, err := Open(Files{Setting: "raft.peerHTTPCAFile", CA: files.CA}, slog.New(slog.DiscardHandler)); err != nil {
		t.Errorf("a CA on its own: %v", err)
	}
	if metric(t, expiryMetric, "raft.peerHTTPCAFile", "") == 0 {
		t.Error("the expiry of a CA on its own is not reported under its setting")
	}
}

const expiryMetric = "codeq_tls_certificate_expiry_timestamp_seconds"

func TestAReplacedCertificateIsUsedByTheNextConnection(t *testing.T) {
	ca := pki.NewCA(t, "cluster")
	n, other := newNode(t, ca, "first"), newNode(t, ca, "other")
	server, client := n.server(), other.peer()
	expectConnected(t, server, client, "first")
	// Nothing changed, so nothing is said.
	ok, failed := reloads(t, "ok"), reloads(t, "failed")
	n.Reload()
	expectEvents(t, n)

	until := time.Now().Add(36 * time.Hour).Truncate(time.Second)
	n.renew(t, "second", pki.Valid(time.Now().Add(-time.Hour), until))
	expectConnected(t, server, client, "first") // not before it is read
	n.Reload()
	expectConnected(t, server, client, "second")
	expectEvents(t, n, "codeq_certificate_reloaded")
	if reloads(t, "ok")-ok != 1 || reloads(t, "failed") != failed {
		t.Errorf("reloads = %v ok, %v failed; want one more ok", reloads(t, "ok")-ok, reloads(t, "failed")-failed)
	}
	if got := metric(t, expiryMetric, setting+".certFile", ""); got != float64(until.Unix()) {
		t.Errorf("expiry = %v, want %v", got, until.Unix())
	}

	// The node presents it to the peers it connects to as well.
	seen := make(chan string, 1)
	listener := other.server()
	listener.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		config, err := other.server().GetConfigForClient(hello)
		config.VerifyConnection = func(state tls.ConnectionState) error {
			seen <- state.PeerCertificates[0].Subject.CommonName
			return nil
		}
		return config, err
	}
	expectConnected(t, listener, n.peer(), "other")
	if name := <-seen; name != "second" {
		t.Errorf("the node presented %q to its peer, want second", name)
	}
}

// A certificate and its key are two files, and a copy by hand replaces them
// one after the other.
func TestFilesThatDoNotFitLeaveTheCertificateAlone(t *testing.T) {
	ca := pki.NewCA(t, "cluster")
	n, client := newNode(t, ca, "first"), newNode(t, ca, "client").peer()
	next := ca.Issue(t, "second")
	pki.Replace(t, n.files.Cert, next.Cert)
	failed := reloads(t, "failed")
	for range 3 {
		n.Reload()
	}
	expectConnected(t, n.server(), client, "first")
	expectEvents(t, n, "codeq_certificate_reload_failed") // once, for the same files
	if got := reloads(t, "failed") - failed; got != 3 {
		t.Errorf("failed reloads = %v, want one for each look at the files", got)
	}

	pki.Replace(t, n.files.Key, next.Key)
	n.Reload()
	expectConnected(t, n.server(), client, "second")
	expectEvents(t, n, "codeq_certificate_reloaded")

	// Each other state of the files is said once too, and what was in use
	// before is good again.
	if err := os.Remove(n.files.CA); err != nil {
		t.Fatal(err)
	}
	n.Reload()
	n.Reload()
	pki.Replace(t, n.files.CA, []byte("nothing in it"))
	n.Reload()
	expectEvents(t, n, "codeq_certificate_reload_failed", "codeq_certificate_reload_failed")
	pki.Replace(t, n.files.CA, ca.PEM)
	n.Reload()
	expectEvents(t, n)
	expectConnected(t, n.server(), client, "second")
}

// A certificate that nobody would take does not replace one that works. Out of
// its time is one way: the clock of a CA can be ahead of the node's.
func TestACertificateThatPeersWouldRefuseIsNotTaken(t *testing.T) {
	ca := pki.NewCA(t, "cluster")
	n, client := newNode(t, ca, "first"), newNode(t, ca, "client").peer()

	n.renew(t, "expired", expired)
	n.Reload()
	expectEvents(t, n, "codeq_certificate_reload_failed")

	pki.Write(t, n.dir, pki.NewCA(t, "stranger").Issue(t, "stranger"), ca)
	n.Reload()
	expectEvents(t, n, "codeq_certificate_reload_failed")

	n.renew(t, "early", pki.Valid(n.clock.Add(time.Minute), n.clock.Add(24*time.Hour)))
	n.Reload()
	n.Reload()
	expectEvents(t, n, "codeq_certificate_reload_failed")
	expectConnected(t, n.server(), client, "first")

	n.clock = n.clock.Add(2 * time.Minute)
	n.Reload()
	expectEvents(t, n, "codeq_certificate_reloaded")
	if got := n.current.Load().chain[0].Subject.CommonName; got != "early" {
		t.Errorf("in use: %s, want the certificate whose time has come", got)
	}
}

// The files of every node go through the same steps when the CA of a cluster
// is replaced: trust both, change the certificates, trust the new one.
func TestReplacingTheCA(t *testing.T) {
	before, after := pki.NewCA(t, "before"), pki.NewCA(t, "after")
	a, b := newNode(t, before, "a"), newNode(t, before, "b")
	everybody := func(step string) {
		t.Helper()
		for _, ends := range [][2]*node{{a, b}, {b, a}} {
			if _, serverErr, clientErr := connect(t, ends[0].server(), ends[1].peer()); serverErr != nil || clientErr != nil {
				t.Errorf("%s: server %v, client %v", step, serverErr, clientErr)
			}
		}
	}
	both := append(bytes.Clone(before.PEM), after.PEM...)
	for _, n := range []*node{a, b} {
		pki.Replace(t, n.files.CA, both)
		n.Reload()
		everybody("one node after the other trusts both")
	}
	for _, n := range []*node{a, b} {
		pair := after.Issue(t, "renewed")
		pki.Replace(t, n.files.Cert, pair.Cert)
		pki.Replace(t, n.files.Key, pair.Key)
		n.Reload()
		everybody("one node after the other has a new certificate")
	}
	left := newNode(t, before, "left behind")
	if _, _, err := connect(t, a.server(), left.peer()); err == nil {
		t.Error("a node that trusts only the old CA took a certificate of the new one")
	}
	for _, n := range []*node{a, b} {
		pki.Replace(t, n.files.CA, after.PEM)
		n.Reload()
		everybody("one node after the other trusts the new one only")
	}
	if _, serverErr, _ := connect(t, a.server(), left.peer()); serverErr == nil {
		t.Error("a certificate of the old CA is still taken")
	}
	if _, _, clientErr := connect(t, left.server(), a.peer()); clientErr == nil {
		t.Error("a node with a certificate of the old CA is still a peer")
	}
}

func TestACertificateThatExpiresWhileItIsInUse(t *testing.T) {
	ca := pki.NewCA(t, "cluster", pki.Valid(time.Now().Add(-time.Hour), time.Now().Add(365*24*time.Hour)))
	n, other := newNode(t, ca, "first"), newNode(t, ca, "other", pki.Valid(time.Now().Add(-time.Hour), time.Now().Add(300*24*time.Hour)))
	tick := func(d time.Duration) {
		n.clock, other.clock = n.clock.Add(d), other.clock.Add(d)
		n.Reload()
	}
	tick(20 * time.Hour)
	expectEvents(t, n)
	tick(3 * time.Hour) // of its 25 hours one is left
	tick(time.Minute)
	expectEvents(t, n, "codeq_certificate_expires_soon")
	expectConnected(t, n.server(), other.peer(), "first")

	tick(2 * time.Hour)
	expectEvents(t, n, "codeq_certificate_expired")
	if _, _, err := connect(t, n.server(), other.peer()); !IsExpired(err) {
		t.Errorf("a peer connected to a server whose certificate has expired: %v", err)
	}
	if _, err, _ := connect(t, other.server(), n.peer()); err == nil {
		t.Error("a server took a certificate that has expired")
	}
	tick(5 * time.Hour)
	expectEvents(t, n)
	tick(2 * time.Hour)
	expectEvents(t, n, "codeq_certificate_expired") // it is repeated, and seldom

	// The server is still up, and that is all it takes.
	n.renew(t, "second", pki.Valid(n.clock.Add(-time.Hour), n.clock.Add(24*time.Hour)))
	n.Reload()
	expectEvents(t, n, "codeq_certificate_reloaded")
	expectConnected(t, n.server(), other.peer(), "second")
	expectConnected(t, other.server(), n.peer(), "other")
}

// A server that starts with an expired certificate cannot make it valid by
// not starting. It says so, and takes a new one as soon as it is there.
func TestStartingWithAnExpiredCertificate(t *testing.T) {
	ca := pki.NewCA(t, "cluster")
	n := newNode(t, ca, "old", expired)
	expectEvents(t, n, "codeq_certificate_expired")
	if err := Check(n.files); !IsExpired(err) || !strings.Contains(err.Error(), "valid from") {
		t.Errorf("Check = %v, want an error about the time", err)
	}
	n.renew(t, "new")
	n.Reload()
	expectConnected(t, n.server(), newNode(t, ca, "client").peer(), "new")

	// An expired CA is as little a reason not to start.
	was := pki.Valid(time.Now().Add(-48*time.Hour), time.Now().Add(-time.Minute))
	newNode(t, pki.NewCA(t, "old CA", was), "node")
}

func TestWhoIsAPeer(t *testing.T) {
	cluster, stranger := pki.NewCA(t, "cluster"), pki.NewCA(t, "stranger")
	n := newNode(t, cluster, "node")

	// The name on the certificate says nothing: the CA does.
	expectConnected(t, newNode(t, cluster, "elsewhere", pki.Hosts("elsewhere.example.com")).server(), n.peer(), "elsewhere")

	outsider := newNode(t, stranger, "outsider")
	if _, _, err := connect(t, outsider.server(), n.peer()); !errors.As(err, new(x509.UnknownAuthorityError)) {
		t.Errorf("connecting to a server of another CA: %v, want it refused", err)
	}
	// The other end checks nothing, so it is the listener that refuses.
	plain := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cluster.Pool(), ServerName: "localhost"}
	if _, err, _ := connect(t, n.server(), plain); err == nil || !strings.Contains(err.Error(), "didn't provide a certificate") {
		t.Errorf("a client without a certificate: %v, want it refused", err)
	}
	plain.Certificates = []tls.Certificate{stranger.Issue(t, "outsider").TLS(t)}
	plain.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &plain.Certificates[0], nil }
	if _, err, _ := connect(t, n.server(), plain); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Errorf("a client with a certificate of another CA: %v, want it refused", err)
	}
	// The CA of the cluster may sign certificates for others too, such as the
	// clients of the API or another server. Those are good for one end only,
	// and one of a node is good for both.
	for end, usage := range map[string]x509.ExtKeyUsage{"client": x509.ExtKeyUsageClientAuth, "server": x509.ExtKeyUsageServerAuth} {
		other := cluster.Issue(t, "other", pki.For(usage)).TLS(t)
		plain.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &other, nil }
		if _, err, _ := connect(t, n.server(), plain); err == nil || !strings.Contains(err.Error(), "incompatible key usage") {
			t.Errorf("a client with a certificate for a %s only: %v, want it refused", end, err)
		}
		posing := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{other}}
		if _, _, err := connect(t, posing, n.peer()); err == nil || !strings.Contains(err.Error(), "incompatible key usage") {
			t.Errorf("connecting to a server with a certificate for a %s only: %v, want it refused", end, err)
		}
	}
}

// listen accepts connections with config and sends one byte on each.
func listen(t *testing.T, config *tls.Config) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("k"))
			_ = conn.Close()
		}
	}()
	return listener.Addr().String()
}

func TestDialer(t *testing.T) {
	cluster, public := pki.NewCA(t, "cluster"), pki.NewCA(t, "public")
	cas := newNode(t, cluster, "unused").files.CA
	ca, err := Open(Files{Setting: "raft.peerHTTPCAFile", CA: cas}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	callerWith := func(pair pki.Pair) *Source {
		files := pki.Write(t, t.TempDir(), pair, cluster)
		source, err := Open(Files{Setting: setting, Cert: files.Cert, Key: files.Key, CA: files.CA}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	own, foreign := callerWith(cluster.Issue(t, "caller")), callerWith(public.Issue(t, "caller"))
	expired := callerWith(cluster.Issue(t, "caller", pki.Valid(time.Now().Add(-time.Hour), time.Now().Add(-time.Minute))))
	forServers := callerWith(cluster.Issue(t, "caller", pki.For(x509.ExtKeyUsageServerAuth)))
	forAnything := callerWith(cluster.Issue(t, "caller", pki.For()))

	peer := newNode(t, cluster, "peer")
	listeners := make(map[tls.ClientAuthType]string)
	for _, auth := range []tls.ClientAuthType{tls.NoClientCert, tls.VerifyClientCertIfGiven, tls.RequireAndVerifyClientCert} {
		listeners[auth] = listen(t, peer.Server(&tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: auth}))
	}
	elsewhere := listen(t, newNode(t, cluster, "peer", pki.Hosts("node-2")).Server(&tls.Config{MinVersion: tls.VersionTLS12}))
	for name, tc := range map[string]struct {
		dialer Dialer
		addr   string
		want   string // part of the error, empty for a connection
	}{
		"no certificate asked for":               {Dialer{CA: ca}, listeners[tls.NoClientCert], ""},
		"asked for, and there is none":           {Dialer{CA: ca}, listeners[tls.VerifyClientCertIfGiven], ""},
		"asked for, and it is given":             {Dialer{CA: ca, Own: own}, listeners[tls.VerifyClientCertIfGiven], ""},
		"asked for, and it is of another CA":     {Dialer{CA: ca, Own: foreign}, listeners[tls.VerifyClientCertIfGiven], ""},
		"asked for, and it is for servers only":  {Dialer{CA: ca, Own: forServers}, listeners[tls.VerifyClientCertIfGiven], ""},
		"required, and it is given":              {Dialer{CA: ca, Own: own}, listeners[tls.RequireAndVerifyClientCert], ""},
		"required, and it lists no use":          {Dialer{CA: ca, Own: forAnything}, listeners[tls.RequireAndVerifyClientCert], ""},
		"asked for, and it has expired":          {Dialer{CA: ca, Own: expired}, listeners[tls.VerifyClientCertIfGiven], ""},
		"required, and there is none":            {Dialer{CA: ca}, listeners[tls.RequireAndVerifyClientCert], "certificate required"},
		"a CA the system does not know":          {Dialer{}, listeners[tls.NoClientCert], "certificate"},
		"the listener is not the host it called": {Dialer{CA: ca}, elsewhere, "127.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.dialer.Timeout = 10 * time.Second
			err := func() error {
				conn, err := tc.dialer.DialTLS(t.Context(), "tcp", tc.addr)
				if err != nil {
					return err
				}
				defer conn.Close()
				_, err = conn.Read(make([]byte, 1))
				return err
			}()
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("DialTLS = %v, want %q", err, tc.want)
			}
		})
	}

	// A client that knows of itself that it will be refused sends nothing.
	for name, tc := range map[string]struct {
		own  *Source
		want string // part of the error, empty for a connection
	}{
		"a certificate they take":    {own, ""},
		"one of another CA":          {foreign, "acceptable CA"},
		"one for servers only":       {forServers, "incompatible key usage"},
		"one that has expired since": {expired, "has expired"},
	} {
		dialer := Dialer{CA: ca, Own: tc.own, Required: true, Timeout: 10 * time.Second}
		conn, err := dialer.DialTLS(t.Context(), "tcp", listeners[tls.RequireAndVerifyClientCert])
		if err == nil {
			_ = conn.Close()
		}
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), "tls.test.certFile: ") || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("DialTLS with %s to a listener that requires one = %v, want %q", name, err, tc.want)
		}
	}

	// A listener that takes the connection and never answers does not hold the
	// caller longer than the timeout.
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	slow := Dialer{CA: ca, Timeout: 50 * time.Millisecond}
	if _, err := slow.DialTLS(t.Context(), "tcp", silent.Addr().String()); !errors.Is(err, os.ErrDeadlineExceeded) && !strings.Contains(err.Error(), "deadline") {
		t.Errorf("DialTLS to a silent listener = %v, want a timeout", err)
	}
}
