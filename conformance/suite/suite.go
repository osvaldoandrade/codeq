// Package suite has the servers that the conformance tests talk to, and what they say to them.
//
//   - Suite is one server with the tokens of several tenants, signed like those of an
//     identity provider.
//   - Server is one server with one token, for tests of what a worker gets and when.
//   - Trio is a cluster of three whose nodes pass requests on to the leader.
//   - Cluster is a cluster whose nodes are stopped and started one by one.
package suite

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// Suite is one server whose producers and workers have either a static token of the platform
// or one that an identity provider has signed.
type Suite struct {
	T          *testing.T
	Key        *rsa.PrivateKey
	Base       string
	WorkerAddr string
	ProdAddr   string
	// Client is the one HTTP client of the suite. Every call reuses its keep-alive
	// connections, and they close with the suite, so a test holds a couple of sockets
	// however many requests it makes.
	Client *http.Client
	// ProducerConn and WorkerConn are dialed on first use and carry every stream the suite
	// opens.
	ProducerConn, WorkerConn *grpc.ClientConn
	// Node is the server. It holds every request and every answer to the OpenAPI document.
	Node *node.Node
}

// New starts a suite. Its server flushes every commit if it is asked to.
func New(t *testing.T, fsync ...bool) *Suite {
	t.Helper()
	return With(t, func(settings *node.Settings) {
		if len(fsync) > 0 && fsync[0] {
			Durable(settings)
		}
	})
}

// Durable makes the server flush every commit, which absolute expiry asks for.
func Durable(settings *node.Settings) { settings.Persist("fsyncOnCommit", true) }

// With starts a suite after prepare has seen its settings. prepare may change a setting, or
// write to the data directory the server is about to open.
func With(t *testing.T, prepare func(settings *node.Settings)) *Suite {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := base64.RawURLEncoding.EncodeToString(key.N.Bytes())
		_, _ = fmt.Fprintf(w, `{"keys":[{"kty":"RSA","kid":%q,"n":%q,"e":"AQAB"}]}`, kid, n)
	}))
	t.Cleanup(jwks.Close)
	streams := node.Addresses(t, 2)
	s := &Suite{T: t, Key: key, WorkerAddr: streams[0], ProdAddr: streams[1]}
	settings := s.ConfigFor(jwks.URL)
	prepare(settings)
	s.Node = node.Configured(t, settings)
	s.Node.Token = StaticProducer
	s.Node.Start()
	s.Base = s.Node.URL()
	wait.Listening(t, s.WorkerAddr, s.ProdAddr)
	transport := &http.Transport{MaxIdleConnsPerHost: 2}
	s.Client = &http.Client{Transport: transport, Timeout: node.RequestTimeout}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		for _, conn := range []*grpc.ClientConn{s.ProducerConn, s.WorkerConn} {
			if conn != nil {
				_ = conn.Close()
			}
		}
	})
	return s
}

const (
	issuer      = "https://identity.binding.test"
	kid         = "binding-kid"
	producerAud = "codeq-producer"
	workerAud   = "codeq-worker"
	// StaticProducer is the token of the platform for producers. Its tenant is local-tenant,
	// as that of StaticWorker.
	StaticProducer = "static-producer-token"
	// StaticWorker is the token of the platform for workers.
	StaticWorker = "static-worker-token"
)

// providers has one static token first, then the identity provider for an audience.
const providers = `{"providers":[{"type":"static","config":%s},
 {"type":"jwks","config":{"jwksUrl":%q,"issuer":%q,"audience":%q,"clockSkew":60000000000,"httpTimeout":5000000000}}]}`

// ConfigFor returns the settings of a server that trusts the keys at jwksURL.
func (s *Suite) ConfigFor(jwksURL string) *node.Settings {
	producer := fmt.Sprintf(`{"token":%q,"subject":"platform-producer","email":"platform@acme.invalid",
 "raw":{"role":"ADMIN","tenantId":"local-tenant"}}`, StaticProducer)
	worker := fmt.Sprintf(`{"token":%q,"subject":"platform-worker","eventTypes":["*"],
 "scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],
 "raw":{"tenantId":"local-tenant"}}`, StaticWorker)
	settings := node.Basic(s.T.TempDir())
	settings.Env, settings.Webhooks = "prod", LocalReceivers()
	settings.ProducerAuthProvider, settings.WorkerAuthProvider = "multi", "multi"
	settings.ProducerAuthConfig = json.RawMessage(fmt.Sprintf(providers, producer, jwksURL, issuer, producerAud))
	settings.WorkerAuthConfig = json.RawMessage(fmt.Sprintf(providers, worker, jwksURL, issuer, workerAud))
	settings.WorkerStreamAddr, settings.ProducerStreamAddr = s.WorkerAddr, s.ProdAddr
	return settings
}

// LocalReceivers lets a server call the receivers of a test, which listen on the loopback
// interface. The default refuses them.
func LocalReceivers() node.WebhookSettings {
	deny := false
	return node.WebhookSettings{DenyPrivateNetworks: &deny}
}

// Server is one server with one token and one keep-alive HTTP client.
type Server struct {
	URL        string
	Client     *http.Client
	StreamAddr string
	// Stop ends the server before the test does.
	Stop func()
	Node *node.Node
}

// Start starts a server with an empty store.
func Start(t *testing.T, shards int) *Server {
	t.Helper()
	return StartAt(t, t.TempDir(), shards)
}

// StartAt starts the server over the data directory dir, after prepare has seen its settings.
func StartAt(t *testing.T, dir string, shards int, prepare ...func(*node.Settings)) *Server {
	t.Helper()
	settings := OneToken(t)
	settings.PersistenceConfig, _ = json.Marshal(map[string]any{"path": dir, "numShards": shards})
	settings.WorkerStreamAddr = node.Addresses(t, 1)[0]
	for _, apply := range prepare {
		apply(settings)
	}
	n := node.Configured(t, settings)
	n.Start()
	transport := &http.Transport{MaxIdleConnsPerHost: 2}
	t.Cleanup(transport.CloseIdleConnections)
	wait.Listening(t, settings.WorkerStreamAddr)
	return &Server{URL: n.URL(), Client: &http.Client{Transport: transport, Timeout: node.RequestTimeout}, StreamAddr: settings.WorkerStreamAddr, Stop: n.Halt, Node: n}
}

// OneOperator returns the settings of OneToken, and lets that token move shards.
func OneOperator(t *testing.T) *node.Settings {
	t.Helper()
	settings := OneToken(t)
	settings.ProducerAuthConfig = json.RawMessage(`{"token":"dev-token","subject":"ops","scopes":["codeq:operator"],"raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`)
	return settings
}

// OneToken returns settings with one token for everything. Workers can give a task back with
// any delay.
func OneToken(t *testing.T) *node.Settings {
	t.Helper()
	settings := node.Basic(t.TempDir())
	settings.ResultWebhookMaxAttempts = 1
	settings.BackoffMaxSeconds = int(time.Hour / time.Second)
	return settings
}
