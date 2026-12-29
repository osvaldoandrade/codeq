package config

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestTheEnvironmentIsSetByCODEQ_ENV(t *testing.T) {
	cleanEnvironment(t)
	file := writeConfig(t, "env: dev\n")
	for name, c := range map[string]struct {
		variables map[string]string
		path      string
		want      string
	}{
		"default":            {nil, "", "dev"},
		"variable":           {map[string]string{"CODEQ_ENV": "prod"}, "", "prod"},
		"variable over file": {map[string]string{"CODEQ_ENV": "prod"}, file, "prod"},
		"file":               {map[string]string{"CODEQ_ENV": ""}, file, "dev"},
		// ENV is the shell's: it names a file to read at startup.
		"the variable of the shell": {map[string]string{"ENV": "/etc/profile"}, "", "dev"},
	} {
		t.Run(name, func(t *testing.T) {
			for variable, value := range c.variables {
				t.Setenv(variable, value)
			}
			cfg, err := LoadConfigOptional(c.path)
			if err != nil || cfg.Env != c.want {
				t.Fatalf("env = %+v, %v; want %s", cfg, err, c.want)
			}
		})
	}
}

func TestTheEnvironmentIsDevOrProd(t *testing.T) {
	static := json.RawMessage(`{"token":"t"}`)
	for valid, names := range map[bool][]string{
		true:  {"dev", "prod", "PROD", " dev "},
		false: {"production", "staging", "test", "development"},
	} {
		for _, env := range names {
			cfg := &Config{
				Env: env, WorkerAudience: "w", WebhookHmacSecret: "s",
				ProducerAuthProvider: "static", ProducerAuthConfig: static, WorkerAuthProvider: "static", WorkerAuthConfig: static,
			}
			keys := invalidKeys(cfg)
			if valid && len(keys) != 0 || !valid && !slices.Equal(keys, []string{"env"}) {
				t.Errorf("env %q: refused %v (%v), want valid %v", env, keys, cfg.Validate(), valid)
			}
		}
	}
}

// In prod a role that is authenticated by the jwks provider needs its key
// set. One that has another provider, or a jwks provider with a block of its
// own, does not read these settings, so nobody is asked for them.
func TestTheKeySetIsRequiredByTheProviderOfEachRole(t *testing.T) {
	const block = `{"jwksUrl":"https://id.example.com/jwks","issuer":"https://id.example.com","audience":"a"}`
	const token = `{"token":"t"}`
	for name, c := range map[string]struct {
		variables map[string]string
		want      []string
	}{
		"no provider named": {nil, []string{"workerJwksUrl", "workerIssuer"}},
		"jwks named":        {map[string]string{"WORKER_AUTH_PROVIDER": "jwks"}, []string{"workerJwksUrl", "workerIssuer"}},
		"the URL only":      {map[string]string{"WORKER_JWKS_URL": "https://id.example.com/jwks"}, []string{"workerIssuer"}},
		"the issuer only":   {map[string]string{"WORKER_ISSUER": "https://id.example.com"}, []string{"workerJwksUrl"}},
		"both": {map[string]string{
			"WORKER_JWKS_URL": "https://id.example.com/jwks", "WORKER_ISSUER": "https://id.example.com",
		}, nil},
		"jwks with its own block":   {map[string]string{"WORKER_AUTH_PROVIDER": "jwks", "WORKER_AUTH_CONFIG": block}, nil},
		"static":                    {map[string]string{"WORKER_AUTH_PROVIDER": "static", "WORKER_AUTH_CONFIG": token}, nil},
		"a provider of a program":   {map[string]string{"WORKER_AUTH_PROVIDER": "apikey"}, nil},
		"static for producers only": {map[string]string{"PRODUCER_AUTH_PROVIDER": "static", "PRODUCER_AUTH_CONFIG": token}, []string{"workerJwksUrl", "workerIssuer"}},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnvironment(t)
			t.Setenv("CODEQ_ENV", "prod")
			t.Setenv("WEBHOOK_HMAC_SECRET", "s")
			for variable, value := range c.variables {
				t.Setenv(variable, value)
			}
			cfg, err := LoadConfigOptional("")
			if err != nil {
				t.Fatal(err)
			}
			if keys := invalidKeys(cfg); !slices.Equal(keys, c.want) {
				t.Errorf("prod asks for %v, want %v (%v)", keys, c.want, cfg.Validate())
			}
			cfg.Env = "dev"
			if err := cfg.Validate(); err != nil {
				t.Errorf("dev asks for them too: %v", err)
			}
		})
	}
}

// Who signs the tokens of producers is up to the configuration: the loader makes
// nothing up, and names no provider for a role that has none.
func TestNoIdentityServiceIsBuiltIn(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("IDENTITY_AUDIENCE", "codeq-producer")
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IdentityServiceURL != "" || cfg.IdentityJwksURL != "" || cfg.IdentityIssuer != "" || cfg.ProducerAuthProvider != "" || cfg.ProducerAuthConfig != nil {
		t.Errorf("the identity settings are %q, %q and %q and the provider is %q %s, want nothing",
			cfg.IdentityServiceURL, cfg.IdentityJwksURL, cfg.IdentityIssuer, cfg.ProducerAuthProvider, cfg.ProducerAuthConfig)
	}
}

// Validate leaves a configuration without a provider for producers to the server,
// which refuses it unless a program has installed a validator.
func TestTheProducerKeySetIsRequiredByTheProviderToo(t *testing.T) {
	static := json.RawMessage(`{"token":"t"}`)
	for name, c := range map[string]struct {
		provider string
		block    json.RawMessage
		want     []string
	}{
		"none":      {"", nil, nil},
		"jwks":      {"jwks", nil, []string{"identityJwksUrl"}},
		"own block": {"jwks", json.RawMessage(`{"jwksUrl":"https://id.example.com/jwks"}`), nil},
		"static":    {"static", static, nil},
	} {
		cfg := &Config{
			Env: "prod", WorkerAudience: "w", WorkerAuthProvider: "static", WorkerAuthConfig: static,
			ProducerAuthProvider: c.provider, ProducerAuthConfig: c.block,
		}
		if keys := invalidKeys(cfg); !slices.Equal(keys, c.want) {
			t.Errorf("%s: prod asks for %v, want %v", name, keys, c.want)
		}
	}
}

// Naming the jwks provider and leaving its configuration to the settings of
// the role used to hand it an empty document.
func TestTheSettingsOfARoleConfigureANamedJWKSProvider(t *testing.T) {
	cleanEnvironment(t)
	for _, named := range []string{"", "jwks"} {
		t.Setenv("WORKER_AUTH_PROVIDER", named)
		t.Setenv("PRODUCER_AUTH_PROVIDER", named)
		t.Setenv("WORKER_JWKS_URL", "https://id.example.com/jwks")
		t.Setenv("WORKER_ISSUER", "https://id.example.com")
		t.Setenv("IDENTITY_SERVICE_URL", "https://id.example.com/")
		t.Setenv("IDENTITY_AUDIENCE", "codeq-producer")
		cfg, err := LoadConfigOptional("")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.WorkerAuthProvider != "jwks" || !sameJSON(t, cfg.WorkerAuthConfig,
			`{"jwksUrl":"https://id.example.com/jwks","issuer":"https://id.example.com","audience":"codeq-worker","clockSkew":60000000000,"httpTimeout":5000000000}`) {
			t.Errorf("named %q: worker = %s %s", named, cfg.WorkerAuthProvider, cfg.WorkerAuthConfig)
		}
		if cfg.ProducerAuthProvider != "jwks" || !sameJSON(t, cfg.ProducerAuthConfig,
			`{"jwksUrl":"https://id.example.com/v1/.well-known/jwks.json","issuer":"https://id.example.com","audience":"codeq-producer","clockSkew":60000000000,"httpTimeout":5000000000}`) {
			t.Errorf("named %q: producer = %s %s", named, cfg.ProducerAuthProvider, cfg.ProducerAuthConfig)
		}
	}
}
