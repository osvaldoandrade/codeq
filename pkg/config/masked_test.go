package config

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// masked returns the output of MaskedYAML and its content.
func masked(t *testing.T, cfg *Config) (string, map[string]any) {
	t.Helper()
	out, err := cfg.MaskedYAML()
	if err != nil {
		t.Fatalf("MaskedYAML: %v", err)
	}
	var settings map[string]any
	if err := yaml.Unmarshal(out, &settings); err != nil {
		t.Fatalf("the output is not YAML: %v\n%s", err, out)
	}
	return string(out), settings
}

func TestMaskedYAMLHidesEverySecret(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("WORKER_AUTH_CONFIG", `{"keys":{"api-key-SECRET":{"subject":"w"}}}`)
	path := writeConfig(t, `
identityServiceUrl: https://svc:url-SECRET@id.example.com/base
identityServiceApiKey: apikey-SECRET
webhookHmacSecret: hmac-SECRET
tracingOtlpEndpoint: https://token-SECRET@collector:4317
producerAuthProvider: static
producerAuthConfig:
  token: token-SECRET
  raw: {role: ADMIN, note: raw-SECRET}
workerAuthProvider: apikey
raft:
  peerHTTPAddrs:
    node-1: http://ops:peer-SECRET@node-1:8080
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	out, settings := masked(t, cfg)
	if strings.Contains(out, "SECRET") {
		t.Errorf("the output holds a secret:\n%s", out)
	}
	for key, want := range map[string]any{
		"identityServiceApiKey": "***",
		"webhookHmacSecret":     "***",
		"producerAuthConfig":    "***",
		"workerAuthConfig":      "***",
		"identityServiceUrl":    "https://***@id.example.com/base",
		"tracingOtlpEndpoint":   "https://***@collector:4317",
		"producerAuthProvider":  "static",
	} {
		if settings[key] != want {
			t.Errorf("%s = %v, want %v", key, settings[key], want)
		}
	}
	// It is the output that is masked, not the configuration.
	if cfg.WebhookHmacSecret != "hmac-SECRET" || cfg.Raft.PeerHTTPAddrs["node-1"] != "http://ops:peer-SECRET@node-1:8080" {
		t.Error("MaskedYAML changed the configuration")
	}
}

// Whatever a later release adds under a name of this kind is masked without
// anybody thinking of it. A number or a boolean is no secret.
func TestWhatIsMasked(t *testing.T) {
	var tree yaml.Node
	if err := yaml.Unmarshal([]byte(`
adminToken: s
clientSecret: s
dbPassword: s
signingKey: s
signingKeys: [s, s]
webhooks: {headers: {apiKey: s}}
maxKeyLength: 200
requireToken: true
unsetSecret: ""
noKeys: []
nothingSecret:
plain: visible
keyFile: /etc/codeq/tls/tls.key
`), &tree); err != nil {
		t.Fatal(err)
	}
	mask("", tree.Content[0])
	var got map[string]any
	if err := tree.Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"adminToken": "***", "clientSecret": "***", "dbPassword": "***", "signingKey": "***", "signingKeys": "***",
		"webhooks":     map[string]any{"headers": map[string]any{"apiKey": "***"}},
		"maxKeyLength": 200, "requireToken": true, "unsetSecret": "", "noKeys": []any{}, "nothingSecret": nil, "plain": "visible",
		"keyFile": "/etc/codeq/tls/tls.key", // where a key is, and not the key
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

// The output shows what the server runs with: every setting is in it, with
// the defaults it was given, the ones of persistenceConfig included. The
// removed switch, which the loader still reads, is not a setting.
func TestMaskedYAMLHasEverySetting(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("PERSISTENCE_CONFIG", `{"numShards":4}`)
	t.Setenv("PORT", "9191")
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatal(err)
	}
	out, settings := masked(t, cfg)
	var keys []string
	for key := range settings {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	read := settingsOf(reflect.TypeFor[file]())
	delete(read, keyAllowProducerAsWorker)
	if want := sortedKeys(read); !slices.Equal(keys, want) {
		t.Errorf("settings = %v\nwant %v", keys, want)
	}
	var tree yaml.Node
	if err := yaml.Unmarshal([]byte(out), &tree); err != nil {
		t.Fatal(err)
	}
	if errs := checkKeys("output", &tree, reflect.TypeFor[file]()); len(errs) != 0 {
		t.Errorf("the output has keys the loader refuses: %v", errs)
	}
	if want := map[string]any{"path": "./codeq-pebble", "fsyncOnCommit": false, "syncIntervalMs": 100, "numShards": 4}; !reflect.DeepEqual(settings["persistenceConfig"], want) {
		t.Errorf("persistenceConfig = %v, want %v", settings["persistenceConfig"], want)
	}
	if settings["port"] != 9191 || settings["env"] != "dev" || settings["defaultLeaseSeconds"] != 300 {
		t.Errorf("port %v, env %v, defaultLeaseSeconds %v", settings["port"], settings["env"], settings["defaultLeaseSeconds"])
	}
}

func TestMaskedYAMLOfABlockThatDoesNotDecode(t *testing.T) {
	const secret = "hunter2"
	for name, cfg := range map[string]*Config{
		"persistence": {PersistenceConfig: json.RawMessage(`{"path":7}`)},
		"producer":    {ProducerAuthConfig: json.RawMessage(secret)},
		"worker":      {WorkerAuthConfig: json.RawMessage(`{"token":"` + secret)},
	} {
		out, err := cfg.MaskedYAML()
		if err == nil || out != nil {
			t.Errorf("%s: %s, %v; want an error", name, out, err)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error repeats the value: %v", name, err)
		}
	}
}
