package config

import (
	"crypto/tls"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// tlsBlocks are the blocks of tls and what their variables start with.
var tlsBlocks = []struct{ key, prefix string }{
	{"tls.default", "TLS_DEFAULT"},
	{"tls.http", "TLS_HTTP"},
	{"tls.workerStream", "TLS_WORKER_STREAM"},
	{"tls.producerStream", "TLS_PRODUCER_STREAM"},
	{"tls.raft", "TLS_RAFT"},
}

// tlsSettings are the settings of a block, what their variables end with and
// the default that docs/security/transport.md gives.
var tlsSettings = []struct{ key, suffix, standard string }{
	{"certFile", "CERT_FILE", "none"},
	{"keyFile", "KEY_FILE", "none"},
	{"clientCAFile", "CLIENT_CA_FILE", "none"},
	{"clientAuth", "CLIENT_AUTH", "`none`"},
	{"minVersion", "MIN_VERSION", "`1.2`"},
}

func tlsTextVariables() []string {
	names := []string{"TLS_RAFT_MODE"}
	for _, block := range tlsBlocks {
		for _, setting := range tlsSettings {
			names = append(names, block.prefix+"_"+setting.suffix)
		}
	}
	return names
}

// certificate is a block with a certificate and nothing else.
func certificate(name string) TLSListenerConfig {
	return TLSListenerConfig{CertFile: name + ".crt", KeyFile: name + ".key"}
}

// mutual is a block that Raft can use.
func mutual(name string) TLSListenerConfig {
	block := certificate(name)
	block.ClientCAFile, block.ClientAuth = name+"-ca.crt", clientAuthRequire
	return block
}

func TestTLSFromYAMLAndEnvironment(t *testing.T) {
	cleanEnvironment(t)
	path := writeConfig(t, `
tls:
  default:
    certFile: /tls/tls.crt
    keyFile: /tls/tls.key
    clientCAFile: /tls/ca.crt
    clientAuth: request
  http:
    certFile: /public/tls.crt
    keyFile: /public/tls.key
    minVersion: 1.3
  raft:
    mode: permissive
    dialTLS: true
raft:
  peerHTTPCAFile: /tls/ca.crt
  allowInsecure: true
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	want := TLSConfig{
		Default: TLSListenerConfig{CertFile: "/tls/tls.crt", KeyFile: "/tls/tls.key", ClientCAFile: "/tls/ca.crt", ClientAuth: "request"},
		HTTP:    TLSListenerConfig{CertFile: "/public/tls.crt", KeyFile: "/public/tls.key", MinVersion: "1.3"},
		Raft:    TLSRaftConfig{Mode: RaftTLSPermissive, DialTLS: true},
	}
	if cfg.TLS != want {
		t.Errorf("tls = %+v\nwant  %+v", cfg.TLS, want)
	}
	if cfg.Raft.PeerHTTPCAFile != "/tls/ca.crt" || !cfg.Raft.AllowInsecure {
		t.Errorf("raft = %+v", cfg.Raft)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}

	// Each variable sets its own setting.
	for _, block := range tlsBlocks {
		t.Setenv(block.prefix+"_CERT_FILE", block.prefix+".crt")
		t.Setenv(block.prefix+"_KEY_FILE", block.prefix+".key")
		t.Setenv(block.prefix+"_CLIENT_CA_FILE", block.prefix+"-ca.crt")
		t.Setenv(block.prefix+"_CLIENT_AUTH", "require")
		t.Setenv(block.prefix+"_MIN_VERSION", "1.3")
	}
	t.Setenv("TLS_RAFT_MODE", "strict")
	t.Setenv("TLS_RAFT_DIAL_TLS", "false")
	t.Setenv("RAFT_PEER_HTTP_CA_FILE", "/other/ca.crt")
	t.Setenv("RAFT_ALLOW_INSECURE", "no")
	if cfg, err = LoadConfig(path); err != nil {
		t.Fatal(err)
	}
	from := func(prefix string) TLSListenerConfig {
		block := mutual(prefix)
		block.MinVersion = "1.3"
		return block
	}
	want = TLSConfig{
		Default:        from("TLS_DEFAULT"),
		HTTP:           from("TLS_HTTP"),
		WorkerStream:   from("TLS_WORKER_STREAM"),
		ProducerStream: from("TLS_PRODUCER_STREAM"),
		Raft:           TLSRaftConfig{TLSListenerConfig: from("TLS_RAFT"), Mode: RaftTLSStrict},
	}
	if cfg.TLS != want {
		t.Errorf("tls from the environment = %+v\nwant  %+v", cfg.TLS, want)
	}
	if cfg.Raft.PeerHTTPCAFile != "/other/ca.crt" || cfg.Raft.AllowInsecure {
		t.Errorf("raft from the environment = %+v", cfg.Raft)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

// TestTheTLSSettingsAreDocumented holds the tables of
// docs/security/transport.md to the settings: every block and every key, with
// its variable and its default.
func TestTheTLSSettingsAreDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/security/transport.md")
	if err != nil {
		t.Fatal(err)
	}
	// What the rows start and end with. The text between is free.
	rows := map[string]string{
		"| `tls.raft.mode` | `TLS_RAFT_MODE` | `off` |":                                "|",
		"| `tls.raft.dialTLS` | `TLS_RAFT_DIAL_TLS` | `false` |":                       "|",
		"| `raft.peerHTTPCAFile` | `RAFT_PEER_HTTP_CA_FILE` | the CAs of the system |": "|",
		"| `raft.allowInsecure` | `RAFT_ALLOW_INSECURE` | `false` |":                   "|",
	}
	var blocks, keys []string
	for _, block := range tlsBlocks {
		blocks = append(blocks, strings.TrimPrefix(block.key, "tls."))
		rows[fmt.Sprintf("| `%s` |", block.key)] = fmt.Sprintf("| `%s_` |", block.prefix)
	}
	for _, setting := range tlsSettings {
		keys = append(keys, setting.key)
		rows[fmt.Sprintf("| `%s` | `%s` | %s |", setting.key, setting.suffix, setting.standard)] = "|"
	}
	lines := strings.Split(string(doc), "\n")
	for start, end := range rows {
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, start) && strings.HasSuffix(line, end) }) {
			t.Errorf("docs/security/transport.md has no row %s ... %s", start, end)
		}
	}
	// A setting that is added has to be added to the lists above, and so to the
	// document.
	for group, documented := range map[any][]string{
		TLSConfig{}:         blocks,
		TLSListenerConfig{}: keys,
		TLSRaftConfig{}:     {"", "mode", "dialTLS"},
	} {
		slices.Sort(documented)
		if got := yamlKeys(group); !slices.Equal(got, documented) {
			t.Errorf("the keys of %T are %v, documented are %v", group, got, documented)
		}
	}
}

// yamlKeys returns the keys of a group of settings, sorted. An embedded one
// has none of its own.
func yamlKeys(group any) []string {
	var keys []string
	for i := range reflect.TypeOf(group).NumField() {
		key, _, _ := strings.Cut(reflect.TypeOf(group).Field(i).Tag.Get("yaml"), ",")
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// Without the group every listener speaks plaintext, as before it existed.
func TestPlaintextIsTheDefault(t *testing.T) {
	cleanEnvironment(t)
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatal(err)
	}
	if want := (TLSConfig{Raft: TLSRaftConfig{Mode: RaftTLSOff}}); cfg.TLS.Effective() != want {
		t.Errorf("effective tls = %+v, want %+v", cfg.TLS.Effective(), want)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestTheDefaultBlockIsForListenersWithoutTheirOwn(t *testing.T) {
	own := certificate("own")
	cfg := TLSConfig{Default: mutual("shared"), WorkerStream: own}
	cfg.Default.ClientAuth = "Request"
	got := cfg.Effective()

	shared := cfg.Default
	shared.ClientAuth, shared.MinVersion = clientAuthRequest, "1.2"
	if got.HTTP != shared || got.ProducerStream != shared {
		t.Errorf("http = %+v, producerStream = %+v, want the default block %+v", got.HTTP, got.ProducerStream, shared)
	}
	// Nothing of the default block reaches a listener with its own.
	own.ClientAuth, own.MinVersion = clientAuthNone, "1.2"
	if got.WorkerStream != own {
		t.Errorf("workerStream = %+v, want its own block %+v", got.WorkerStream, own)
	}
	// Raft takes the files and not the clientAuth, and stays off: a default
	// block added in a rolling restart must not cut a node off its peers.
	shared.ClientAuth = clientAuthRequire
	if want := (TLSRaftConfig{TLSListenerConfig: shared, Mode: RaftTLSOff}); got.Raft != want {
		t.Errorf("raft = %+v, want %+v", got.Raft, want)
	}
	if again := got.Effective(); again != got {
		t.Errorf("the effective settings of the effective settings are others: %+v, want %+v", again, got)
	}
}

func TestTLSSettingsThatStopTheStart(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Config)
		want   []string
	}{
		"nothing set":               {func(*Config) {}, nil},
		"a certificate":             {func(c *Config) { c.TLS.HTTP = certificate("a") }, nil},
		"every listener":            {func(c *Config) { c.TLS = everywhere(RaftTLSStrict) }, nil},
		"no key":                    {func(c *Config) { c.TLS.HTTP.CertFile = "a.crt" }, []string{"tls.http.keyFile"}},
		"no certificate":            {func(c *Config) { c.TLS.WorkerStream.KeyFile = "a.key" }, []string{"tls.workerStream.certFile"}},
		"only a version":            {func(c *Config) { c.TLS.HTTP.MinVersion = "1.3" }, []string{"tls.http.certFile", "tls.http.keyFile"}},
		"a part over the default":   {func(c *Config) { c.TLS.Default, c.TLS.HTTP.MinVersion = certificate("a"), "1.2" }, []string{"tls.http.certFile", "tls.http.keyFile"}},
		"an old version":            {func(c *Config) { c.TLS.Default = certificate("a"); c.TLS.Default.MinVersion = "1.1" }, []string{"tls.default.minVersion"}},
		"an unknown clientAuth":     {func(c *Config) { c.TLS.HTTP = mutual("a"); c.TLS.HTTP.ClientAuth = "optional" }, []string{"tls.http.clientAuth"}},
		"clientAuth without a CA":   {func(c *Config) { c.TLS.ProducerStream = mutual("a"); c.TLS.ProducerStream.ClientCAFile = "" }, []string{"tls.producerStream.clientCAFile"}},
		"a CA without clientAuth":   {func(c *Config) { c.TLS.HTTP = mutual("a"); c.TLS.HTTP.ClientAuth = "" }, []string{"tls.http.clientAuth"}},
		"a CA that is not used":     {func(c *Config) { c.TLS.HTTP = mutual("a"); c.TLS.HTTP.ClientAuth = "none" }, nil},
		"an unknown mode":           {func(c *Config) { c.TLS.Raft.Mode = "on" }, []string{"tls.raft.mode"}},
		"no mode":                   {func(c *Config) { c.TLS.Raft.TLSListenerConfig = mutual("a") }, []string{"tls.raft.mode"}},
		"off with a certificate":    {func(c *Config) { c.TLS.Raft = TLSRaftConfig{TLSListenerConfig: mutual("a"), Mode: "Off"} }, nil},
		"strict without a block":    {func(c *Config) { c.TLS.Raft.Mode = "strict" }, []string{"tls.raft.certFile", "tls.raft.clientCAFile"}},
		"strict on the default":     {func(c *Config) { c.TLS.Default, c.TLS.Raft.Mode = mutual("a"), "strict" }, nil},
		"a default without a CA":    {func(c *Config) { c.TLS.Default, c.TLS.Raft.Mode = certificate("a"), "permissive" }, []string{"tls.raft.clientCAFile"}},
		"Raft without client auth":  {func(c *Config) { c.TLS = everywhere(RaftTLSStrict); c.TLS.Raft.ClientAuth = "request" }, []string{"tls.raft.clientAuth"}},
		"dialTLS while off":         {func(c *Config) { c.TLS.Raft.DialTLS = true }, []string{"tls.raft.dialTLS"}},
		"dialTLS while permissive":  {func(c *Config) { c.TLS = everywhere(RaftTLSPermissive); c.TLS.Raft.DialTLS = true }, nil},
		"strict after dialTLS":      {func(c *Config) { c.TLS = everywhere(RaftTLSStrict); c.TLS.Raft.DialTLS = true }, nil},
		"its own URL in plaintext":  {func(c *Config) { c.TLS.Default = certificate("a") }, nil},
		"the same in a Raft member": {func(c *Config) { c.TLS.Default, c.Raft = certificate("a"), member("http://node-1:8080") }, []string{"raft.peerHTTPAddrs[node-1]"}},
		"an https URL":              {func(c *Config) { c.TLS.Default, c.Raft = certificate("a"), member("https://node-1:8080") }, nil},
		"TLS ends in a proxy":       {func(c *Config) { c.Raft = member("https://node-1") }, nil},
	} {
		cfg := &Config{Env: "dev", WorkerAudience: "w"}
		tc.change(cfg)
		if keys := invalidKeys(cfg); !slices.Equal(keys, tc.want) {
			t.Errorf("%s: refused %v, want %v (%v)", name, keys, tc.want, cfg.Validate())
		}
	}
}

// everywhere is a certificate of its own for every listener.
func everywhere(mode string) TLSConfig {
	return TLSConfig{
		Default: certificate("default"), HTTP: certificate("http"), WorkerStream: mutual("worker"), ProducerStream: mutual("producer"),
		Raft: TLSRaftConfig{TLSListenerConfig: mutual("raft"), Mode: mode},
	}
}

// member is a node of a cluster that its peers reach at url. Something else
// protects its Raft port.
func member(url string) RaftConfig {
	return RaftConfig{Enabled: true, SelfID: "node-1", BindAddr: "10.0.0.1:7000", AllowInsecure: true, PeerHTTPAddrs: map[string]string{
		"node-1": url,
		"node-2": "http://node-2:8080", // not switched yet
	}}
}

// A Raft port without TLS that other machines can reach stops the start,
// unless the configuration says that it is meant. v0.8.0 warned about it.
func TestPlaintextRaftOffLoopbackStopsTheStart(t *testing.T) {
	const refused = "raft.allowInsecure"
	node := func(addr string) RaftConfig { return RaftConfig{Enabled: true, SelfID: "node-1", BindAddr: addr} }
	allowed := func(addr string) RaftConfig {
		raft := node(addr)
		raft.AllowInsecure = true
		return raft
	}
	with := func(mode string) TLSConfig {
		return TLSConfig{Raft: TLSRaftConfig{TLSListenerConfig: mutual("raft"), Mode: mode}}
	}
	for name, tc := range map[string]struct {
		raft RaftConfig
		tls  TLSConfig
		want []string
	}{
		"every interface":    {raft: node(":7000"), want: []string{refused}},
		"a wildcard":         {raft: node("[::]:7000"), want: []string{refused}},
		"one interface":      {raft: node("10.0.0.7:7000"), want: []string{refused}},
		"a name":             {raft: node("codeq-0.codeq:7000"), want: []string{refused}},
		"off, as it is said": {raft: node(":7000"), tls: TLSConfig{Raft: TLSRaftConfig{Mode: "Off"}}, want: []string{refused}},
		"off with a certificate": {
			raft: node(":7000"), tls: TLSConfig{Raft: TLSRaftConfig{TLSListenerConfig: mutual("raft"), Mode: RaftTLSOff}}, want: []string{refused},
		},
		// A certificate for the other listeners does not turn TLS on for Raft.
		"a certificate in the default block": {raft: node(":7000"), tls: TLSConfig{Default: mutual("default")}, want: []string{refused}},

		"without Raft":           {raft: RaftConfig{BindAddr: ":7000"}},
		"loopback":               {raft: node("127.0.0.2:7000")},
		"loopback over IPv6":     {raft: node("[::1]:7000")},
		"localhost":              {raft: node("LocalHost:7000")},
		"allowed":                {raft: allowed(":7000")},
		"strict":                 {raft: node(":7000"), tls: with(RaftTLSStrict)},
		"permissive":             {raft: node(":7000"), tls: with(RaftTLSPermissive)},
		"strict on the default":  {raft: node(":7000"), tls: TLSConfig{Default: mutual("default"), Raft: TLSRaftConfig{Mode: RaftTLSStrict}}},
		"permissive and allowed": {raft: allowed(":7000"), tls: with(RaftTLSPermissive)},

		// One mistake is one error: these have theirs already.
		"no address":      {raft: node(""), want: []string{"raft.bindAddr"}},
		"no port":         {raft: node("10.0.0.7"), want: []string{"raft.bindAddr"}},
		"an unknown mode": {raft: node(":7000"), tls: with("on"), want: []string{"tls.raft.mode"}},
		"no mode":         {raft: node(":7000"), tls: with(""), want: []string{"tls.raft.mode"}},
	} {
		cfg := &Config{Env: "dev", WorkerAudience: "w", Raft: tc.raft, TLS: tc.tls}
		if keys := invalidKeys(cfg); !slices.Equal(keys, tc.want) {
			t.Errorf("%s: refused %v, want %v (%v)", name, keys, tc.want, cfg.Validate())
		}
	}

	// The error is one line, and has the setting, the address and both ways out.
	cfg := &Config{Env: "dev", WorkerAudience: "w", Raft: node("10.0.0.7:7000")}
	want := `raft.allowInsecure is not true, and Raft would listen without TLS at raft.bindAddr "10.0.0.7:7000", which is off loopback: ` +
		"nothing encrypts what it replicates there, and nothing identifies a peer. " +
		"Give the nodes certificates (tls.raft, see docs/security/transport.md), " +
		"or set raft.allowInsecure: true where something else protects the port"
	if err := cfg.Validate(); err == nil || err.Error() != want {
		t.Errorf("Validate:\n%v\nwant\n%s", err, want)
	}

	// The document shows the error as the server prints it.
	doc, err := os.ReadFile("../../docs/security/transport.md")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Raft.BindAddr = ":7000"
	if shown := "  [ERROR] " + cfg.Validate().Error() + "\n"; !strings.Contains(string(doc), shown) {
		t.Errorf("docs/security/transport.md does not have the line\n%s", shown)
	}
}

func TestTLSSettingsAsCryptoTLSHasThem(t *testing.T) {
	for word, want := range map[string]tls.ClientAuthType{
		"": tls.NoClientCert, "none": tls.NoClientCert, "request": tls.VerifyClientCertIfGiven, "Require": tls.RequireAndVerifyClientCert,
	} {
		if got := (TLSListenerConfig{ClientAuth: word}).ClientAuthType(); got != want {
			t.Errorf("clientAuth %q = %v, want %v", word, got, want)
		}
	}
	for version, want := range map[string]uint16{"": tls.VersionTLS12, "1.2": tls.VersionTLS12, "1.3": tls.VersionTLS13} {
		if got := (TLSListenerConfig{MinVersion: version}).MinVersionID(); got != want {
			t.Errorf("minVersion %q = %x, want %x", version, got, want)
		}
	}
}

// --validate shows what each listener runs with, and the paths in full.
func TestMaskedYAMLShowsTheEffectiveTLS(t *testing.T) {
	cfg := &Config{TLS: TLSConfig{Default: mutual("/tls/shared"), Raft: TLSRaftConfig{Mode: RaftTLSStrict}}}
	out, _ := masked(t, cfg)
	for _, want := range []string{"keyFile: /tls/shared.key", "clientAuth: require", `minVersion: "1.2"`} {
		if n := strings.Count(out, want); n != len(tlsBlocks) {
			t.Errorf("the output has %d times %q, want one for each of the %d blocks:\n%s", n, want, len(tlsBlocks), out)
		}
	}
	if cfg.TLS.HTTP.Enabled() {
		t.Error("MaskedYAML changed the configuration")
	}
}
