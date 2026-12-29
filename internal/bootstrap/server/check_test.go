package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/jwks"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/static"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// checkable is a configuration that CheckConfig accepts, on a data directory
// that does not exist.
func checkable(t *testing.T) *config.Config {
	t.Helper()
	persistence, err := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "pebble")})
	if err != nil {
		t.Fatal(err)
	}
	return &config.Config{
		Env: "dev", WorkerAudience: "codeq-worker", PersistenceConfig: persistence,
		ProducerAuthProvider: "static", ProducerAuthConfig: json.RawMessage(`{"token":"p"}`),
		WorkerAuthProvider: "static", WorkerAuthConfig: json.RawMessage(`{"token":"w"}`),
	}
}

// setShards gives the configuration n shards.
func setShards(c *config.Config, n int) {
	pebble, _ := c.Pebble()
	pebble.NumShards = n
	c.PersistenceConfig, _ = json.Marshal(pebble)
}

// Every configuration is given to NewApplication as well. The check is worth
// something only as long as the two agree. The addresses have port 0, which
// takes one that is free.
func TestCheckConfigFindsWhatNewApplicationWouldRefuse(t *testing.T) {
	free, err := ports.Free(1)
	if err != nil {
		t.Fatal(err)
	}
	// Where a port of 0 is no use: another shard counts on from it.
	bindAddr := fmt.Sprintf("127.0.0.1:%d", free[0])
	const lastAddr = "127.0.0.1:65535"
	keySet := `{"jwksUrl":"https://id.example.com/jwks","issuer":"https://id.example.com"}`
	for name, c := range map[string]struct {
		change func(*config.Config)
		want   []string
	}{
		"nothing": {func(*config.Config) {}, nil},
		"an unknown provider": {
			func(c *config.Config) { c.ProducerAuthProvider = "jwsk" },
			[]string{`producerAuthProvider "jwsk": `},
		},
		"a provider without its token": {
			func(c *config.Config) { c.WorkerAuthConfig = json.RawMessage(`{"subject":"w"}`) },
			[]string{`workerAuthProvider "static": static auth: token is required`},
		},
		"both roles": {
			func(c *config.Config) { c.ProducerAuthProvider, c.WorkerAuthProvider = "a", "b" },
			[]string{`producerAuthProvider "a": `, `workerAuthProvider "b": `},
		},
		// Config.Validate has the error. A server built without asking it does
		// not quietly run in UTC either.
		"an unknown time zone": {func(c *config.Config) { c.Timezone = "America/Sao_Paolo" }, nil},
		// The provider only knows that it has no audience. The error says
		// which settings it comes from.
		"a producer key set without an audience": {
			func(c *config.Config) {
				c.ProducerAuthProvider, c.ProducerAuthConfig = "jwks", json.RawMessage(keySet)
			},
			[]string{`producerAuthProvider "jwks": audience is required (it is configured by producerAuthConfig or, without it, identityServiceUrl, identityJwksUrl, identityIssuer and identityAudience)`},
		},
		"a worker key set without an audience": {
			func(c *config.Config) {
				c.WorkerAuthProvider, c.WorkerAuthConfig = "jwks", json.RawMessage(keySet)
			},
			[]string{`workerAuthProvider "jwks": audience is required (it is configured by workerAuthConfig or, without it, workerJwksUrl, workerIssuer and workerAudience)`},
		},
		"a scheme that callbacks cannot have": {
			func(c *config.Config) { c.Webhooks.AllowedSchemes = []string{"https", "ftp"} },
			[]string{`webhooks.allowedSchemes: "ftp" is not supported`},
		},
		"a host that is a URL": {
			func(c *config.Config) { c.Webhooks.AllowedHosts = []string{"https://hooks.example.com"} },
			[]string{`webhooks.allowedHosts: "https://hooks.example.com" is not a host name`},
		},
		// It needs no stream for that: over HTTP it could take no task either.
		"no provider for producers": {
			func(c *config.Config) { c.ProducerAuthProvider = "" },
			[]string{"identityServiceUrl is required, or identityJwksUrl with identityIssuer: "},
		},
		"no provider for producers in prod": {
			func(c *config.Config) { c.Env, c.WebhookHmacSecret, c.ProducerAuthProvider = "prod", "s", "" },
			[]string{"identityServiceUrl is required, or identityJwksUrl with identityIssuer: "},
		},
		"no provider for workers": {func(c *config.Config) { c.WorkerAuthProvider = "" }, nil},
		"streams that could authenticate nobody": {
			func(c *config.Config) {
				c.WorkerAuthProvider, c.ProducerAuthProvider = "", ""
				c.WorkerStreamAddr, c.ProducerStreamAddr = "127.0.0.1:0", "127.0.0.1:0"
			},
			[]string{errNoIdentity.Error(), errNoWorkerValidator.Error()},
		},
		// The provider that failed has its error; the stream has none of its own.
		"a stream whose provider failed": {
			func(c *config.Config) { c.WorkerAuthProvider, c.WorkerStreamAddr = "nope", "127.0.0.1:0" },
			[]string{`workerAuthProvider "nope": `},
		},
		"raft timings that contradict each other": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "127.0.0.1:0", HeartbeatMS: 250}
			},
			[]string{"raft timings: LeaderLeaseTimeout (500ms) cannot be larger than heartbeat timeout (250ms)"},
		},
		"timings and a missing id": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, BindAddr: "127.0.0.1:0", ElectionMS: 100}
			},
			[]string{"raft timings: ElectionTimeout (100ms) must be equal or greater than Heartbeat Timeout (1s)"},
		},
		"timings without raft": {func(c *config.Config) { c.Raft.HeartbeatMS = 1 }, nil},
		"a single voter without a port": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "127.0.0.1:0", Peers: map[string]string{"a": "host"}}
			},
			[]string{"raft.peers[a]: bindAddrForShard: address host: missing port"},
		},
		// Raft announces the address it listens on.
		"a wildcard to announce": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: ":0"}
			},
			[]string{`raft.bindAddr ":0" is a wildcard address`},
		},
		"another wildcard": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "[::]:0"}
			},
			[]string{`raft.bindAddr "[::]:0" is a wildcard address`},
		},
		// Anything else can listen on it, but a shard cannot count on from it.
		"a port with a name": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "127.0.0.1:https"}
			},
			[]string{`raft.bindAddr: bindAddrForShard: invalid port "https"`},
		},
		"several shards on any port": {
			func(c *config.Config) {
				setShards(c, 3)
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "127.0.0.1:0"}
			},
			[]string{"raft.bindAddr: bindAddrForShard: port 0 only supported"},
		},
		"a shard past the last port": {
			func(c *config.Config) {
				setShards(c, 2)
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: lastAddr}
			},
			[]string{"raft.bindAddr: bindAddrForShard: shard 1 would use port 65536"},
		},
		"a shard that a peer has no port for": {
			func(c *config.Config) {
				setShards(c, 2)
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: bindAddr, Peers: map[string]string{"a": bindAddr, "b": lastAddr}}
			},
			[]string{"raft.peers[b]: bindAddrForShard: shard 1 would use port 65536"},
		},
		"a shard that a peer cannot be dialed for": {
			func(c *config.Config) {
				setShards(c, 2)
				c.Raft = config.RaftConfig{
					Enabled: true, SelfID: "a", BindAddr: bindAddr,
					Peers: map[string]string{"a": bindAddr, "b": "127.0.0.1:7000"}, PeerDialAddrs: map[string]string{"b": lastAddr},
				}
			},
			[]string{"raft.peerDialAddrs[b]: bindAddrForShard: shard 1 would use port 65536"},
		},
		"several shards of a single voter without a port": {
			func(c *config.Config) {
				setShards(c, 2)
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: bindAddr, Peers: map[string]string{"a": "127.0.0.1:0"}}
			},
			[]string{"raft.peers[a]: bindAddrForShard: port 0 only supported"},
		},
		// The shared listener derives no port.
		"several shards on the last port with the shared listener": {
			func(c *config.Config) {
				setShards(c, 2)
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "127.0.0.1:0", MuxEnabled: true, Peers: map[string]string{"a": bindAddr, "b": lastAddr}}
			},
			nil,
		},
		// What follows is an error of Config.Validate and has none here.
		"Raft in plaintext where other machines reach it": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: ":0", MuxEnabled: true}
			},
			nil,
		},
		"an address without a port": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "7000"}
			},
			nil,
		},
		"a port that does not exist": {
			func(c *config.Config) {
				setShards(c, 2)
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "127.0.0.1:99999"}
			},
			nil,
		},
		"a port that does not exist for the shared listener": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "127.0.0.1:99999", MuxEnabled: true}
			},
			nil,
		},
		"a space before the address": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: " 127.0.0.1:0"}
			},
			nil,
		},
		"a peer whose port does not exist": {
			func(c *config.Config) {
				setShards(c, 2)
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: bindAddr, Peers: map[string]string{"a": bindAddr, "b": "127.0.0.1:99999"}}
			},
			nil,
		},
		"a stream on a port that does not exist":         {func(c *config.Config) { c.WorkerStreamAddr = ":99999" }, nil},
		"another stream on a port nobody has a name for": {func(c *config.Config) { c.ProducerStreamAddr = "127.0.0.1:nosuchport" }, nil},
		"a stream with spaces around its address":        {func(c *config.Config) { c.WorkerStreamAddr = " 127.0.0.1:0 " }, nil},
		// Behind the shared listener a single voter never dials its own entry.
		"the same with the shared listener": {
			func(c *config.Config) {
				c.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: "127.0.0.1:0", MuxEnabled: true, Peers: map[string]string{"a": "host"}}
			},
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := checkable(t)
			c.change(cfg)
			err := CheckConfig(cfg)
			var lines []string
			if err != nil {
				lines = strings.Split(err.Error(), "\n")
			}
			if !slices.EqualFunc(lines, c.want, strings.HasPrefix) {
				t.Errorf("got the errors\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(c.want, "\n"))
			}

			accepted := cfg.Validate() == nil && err == nil
			app, startErr := NewApplication(cfg)
			if startErr == nil {
				_ = app.TracingShutdown(context.Background())
			}
			if accepted != (startErr == nil) {
				t.Errorf("accepted = %v, and NewApplication returns %v", accepted, startErr)
			}
		})
	}
}

type fixedValidator struct{}

func (fixedValidator) Validate(string) (*auth.Claims, error) { return nil, auth.ErrInvalidToken }

// A validator that the program installs takes the place of the configured
// provider, which is then never built.
func TestCheckConfigKnowsTheInstalledValidators(t *testing.T) {
	cfg := checkable(t)
	cfg.ProducerAuthProvider, cfg.WorkerAuthProvider = "nope", ""
	cfg.WorkerStreamAddr = ":9091"
	if err := CheckConfig(cfg, WithProducerValidator(fixedValidator{}), WithWorkerValidator(fixedValidator{})); err != nil {
		t.Errorf("CheckConfig: %v", err)
	}
	// Nor does the configuration have to name one, and neither check nor start asks
	// for the settings of an identity provider in prod.
	cfg = checkable(t)
	cfg.Env, cfg.WebhookHmacSecret, cfg.ProducerAuthProvider = "prod", "s", ""
	if err := errors.Join(cfg.Validate(), CheckConfig(cfg, WithProducerValidator(fixedValidator{}))); err != nil {
		t.Errorf("without a provider for producers: %v", err)
	}
	app, err := NewApplication(cfg, WithProducerValidator(fixedValidator{}))
	if err != nil {
		t.Fatalf("NewApplication without a provider for producers: %v", err)
	}
	_ = app.TracingShutdown(context.Background())

	refused := errors.New("refused")
	if err := CheckConfig(cfg, func(*Application) error { return refused }); !errors.Is(err, refused) {
		t.Errorf("CheckConfig = %v, want the error of the option too", err)
	}
}

// Everything the server would open is out of reach here: a data directory
// below a file, and listeners on ports that are taken.
func TestCheckConfigOpensNothing(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := checkable(t)
	cfg.PersistenceConfig, _ = json.Marshal(map[string]any{"path": filepath.Join(file, "pebble"), "numShards": 2})
	cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = taken.Addr().String(), taken.Addr().String()
	cfg.Raft = config.RaftConfig{Enabled: true, SelfID: "a", BindAddr: taken.Addr().String(), Peers: map[string]string{"a": taken.Addr().String()}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := CheckConfig(cfg); err != nil {
		t.Errorf("CheckConfig: %v", err)
	}
}
