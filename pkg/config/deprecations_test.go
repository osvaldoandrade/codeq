package config

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNothingIsDeprecatedByDefault(t *testing.T) {
	cleanEnvironment(t)
	loaded, err := LoadConfigOptional("")
	if err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]*Config{"zero": {}, "defaults": loaded, "a shortcut": {DevAllowRoleHeader: true}} {
		if got := cfg.Deprecations(); len(got) != 0 {
			t.Errorf("%s: %+v, want no deprecated setting", name, got)
		}
	}
}

// producerSwitch is a configuration with allowProducerAsWorker in the file, as
// the variable or in both. An empty field leaves it out.
type producerSwitch struct{ file, env string }

// load loads the configuration with each loader that can: LoadConfig needs a
// file.
func (s producerSwitch) load(t *testing.T) map[string]func() (*Config, error) {
	t.Helper()
	cleanEnvironment(t)
	t.Setenv(envAllowProducerAsWorker, s.env)
	if s.file == "" {
		return map[string]func() (*Config, error){"no file": func() (*Config, error) { return LoadConfigOptional("") }}
	}
	path := writeConfig(t, "port: 8181\nallowProducerAsWorker: "+s.file+"\n")
	calls := make(map[string]func() (*Config, error), len(loaders))
	for name, load := range loaders {
		calls[name] = func() (*Config, error) { return load(path) }
	}
	return calls
}

// The server cannot do what allowProducerAsWorker asks for when it is on, so
// that configuration does not load. The error names each place that has to
// change, and what does the job now.
func TestAllowProducerAsWorkerIsRefusedWhenItIsOn(t *testing.T) {
	const key, variable = "allowProducerAsWorker", "ALLOW_PRODUCER_AS_WORKER"
	for name, tc := range map[string]struct {
		producerSwitch
		want []string
	}{
		"in the file":                         {producerSwitch{file: "true"}, []string{key}},
		"in the environment":                  {producerSwitch{env: "true"}, []string{variable}},
		"in the environment, in another word": {producerSwitch{env: " Yes "}, []string{variable}},
		"in both":                             {producerSwitch{file: "true", env: "1"}, []string{key, variable}},
		"in the environment, not in the file": {producerSwitch{file: "false", env: "true"}, []string{variable}},
	} {
		t.Run(name, func(t *testing.T) {
			for loader, load := range tc.load(t) {
				cfg, err := load()
				if cfg != nil {
					t.Fatalf("%s: the configuration was loaded: %+v", loader, cfg)
				}
				var got []string
				for _, removed := range removedKeys(err) {
					got = append(got, removed.Key)
					if removed.Env != (removed.Key == variable) || removed.RemovedIn != "v0.7.0" || removed.Replacement != "" {
						t.Errorf("%s: removed = %+v, want a setting of v0.7.0 that no other key replaces", loader, removed)
					}
					requireMessage(t, removed, "worker scopes", "eventTypes", "delete this setting")
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("%s: refused for %q, want %q (%v)", loader, got, tc.want, err)
				}
			}
		})
	}
	// A file that is not there does not hide what the environment says.
	cleanEnvironment(t)
	t.Setenv(variable, "true")
	for _, load := range loaders {
		_, err := load(filepath.Join(t.TempDir(), "missing.yml"))
		requireRemoved(t, err, variable)
	}
}

// Off is how the server works without the setting, so nothing changes and the
// configuration loads. Deprecations names each line there is to delete. An
// empty one says nothing.
func TestAllowProducerAsWorkerIsSuperfluousWhenItIsOff(t *testing.T) {
	const inFile, inEnvironment = `configuration key "allowProducerAsWorker"`, `environment variable "ALLOW_PRODUCER_AS_WORKER"`
	for name, tc := range map[string]struct {
		producerSwitch
		want []string
	}{
		"in the file":                         {producerSwitch{file: "false"}, []string{inFile}},
		"in the environment":                  {producerSwitch{env: "false"}, []string{inEnvironment}},
		"in the environment, in another word": {producerSwitch{env: " No "}, []string{inEnvironment}},
		"in both":                             {producerSwitch{file: "false", env: "0"}, []string{inFile, inEnvironment}},
		// The variable wins. The line in the file goes with it: alone it
		// would turn the setting on.
		"in the environment, not in the file": {producerSwitch{file: "true", env: "false"}, []string{inFile, inEnvironment}},
		"nowhere":                             {},
		"an empty key":                        {producerSwitch{file: "null"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			for loader, load := range tc.load(t) {
				cfg, err := load()
				if err != nil {
					t.Fatalf("%s: %v", loader, err)
				}
				got := cfg.Deprecations()
				if len(got) != len(tc.want) {
					t.Fatalf("%s: deprecated settings %+v, want %q", loader, got, tc.want)
				}
				for i, d := range got {
					want := tc.want[i] + " was removed in v0.7.0: it is off, which is how the server works without it; delete this setting; see UPGRADING.md "
					if d.Setting != "allowProducerAsWorker" || !strings.HasPrefix(d.Message, want) {
						t.Errorf("%s: %+v, want the setting and a message that begins %q", loader, d, want)
					}
				}
				if err := cfg.Validate(); err != nil {
					t.Errorf("%s: Validate refuses it: %v", loader, err)
				}
				if out, _ := masked(t, cfg); strings.Contains(out, "allowProducerAsWorker") {
					t.Errorf("%s: the effective configuration still has the setting:\n%s", loader, out)
				}
			}
		})
	}
}

// A value that is neither on nor off is a mistake, as in every boolean.
func TestAllowProducerAsWorkerIsABoolean(t *testing.T) {
	for _, value := range []string{"maybe", "[true]", "2"} {
		for loader, load := range (producerSwitch{file: value}).load(t) {
			var problem *FileError
			if _, err := load(); !errors.As(err, &problem) || !strings.HasPrefix(problem.Problem, "line 2: ") || strings.Contains(err.Error(), "\n") {
				t.Errorf("%s, %s in the file: %v, want the error about line 2 alone", loader, value, err)
			}
		}
	}
	for loader, load := range (producerSwitch{file: "false", env: "on"}).load(t) {
		var problem *EnvError
		if _, err := load(); !errors.As(err, &problem) || problem.Name != "ALLOW_PRODUCER_AS_WORKER" || strings.Contains(err.Error(), "\n") {
			t.Errorf("%s, on in the environment: %v, want the error about the variable alone", loader, err)
		}
	}
}

// An operator who checks a configuration sees what there is to delete next to
// what there is to correct.
func TestCheckKeepsTheNoticesOfAnInvalidConfiguration(t *testing.T) {
	cleanEnvironment(t)
	cfg, err := Check(writeConfig(t, "prot: 8080\nallowProducerAsWorker: false\n"))
	if err == nil || cfg == nil || len(cfg.Deprecations()) != 1 {
		t.Fatalf("Check = %+v, %v; want the error and one deprecated setting", cfg, err)
	}
}

// TestTheCatalogSettingsAreDeprecated: the cluster version has taken the place
// of both, so each one that is set gets a notice that says what to look at
// before it goes, next to the notice of a setting that is gone. A blank one is
// not set.
func TestTheCatalogSettingsAreDeprecated(t *testing.T) {
	cleanEnvironment(t)
	t.Setenv("RAFT_SCHEDULE_CATALOG_PROTOCOL", "v1")
	cfg, err := LoadConfig(writeConfig(t, "allowProducerAsWorker: false\nraft:\n  topicCatalogProtocol: v1\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Deprecations()
	if again := cfg.Deprecations(); len(got) != 3 || !slices.Equal(got, again) {
		t.Fatalf("deprecated settings %+v, then %+v; want the one that is gone and the two catalogs, both times", got, again)
	}
	for i, start := range []string{
		`configuration key "allowProducerAsWorker" was removed in v0.7.0: `,
		`configuration key "raft.topicCatalogProtocol" (RAFT_TOPIC_CATALOG_PROTOCOL) is deprecated and v1.0.0 does not start with it: `,
		`configuration key "raft.scheduleCatalogProtocol" (RAFT_SCHEDULE_CATALOG_PROTOCOL) is deprecated and v1.0.0 does not start with it: `,
	} {
		if d := got[i]; !strings.HasPrefix(d.Message, start) || !strings.Contains(start, `"`+d.Setting+`"`) {
			t.Errorf("%+v, want a message that begins %q", d, start)
		}
	}
	for _, d := range got[1:] {
		for _, want := range []string{"clusterVersion 1", "docs/upgrading.md"} {
			if !strings.Contains(d.Message, want) {
				t.Errorf("%s: the message does not mention %q: %s", d.Setting, want, d.Message)
			}
		}
	}

	cfg.Raft.TopicCatalogProtocol, cfg.Raft.ScheduleCatalogProtocol = "", " "
	if got := cfg.Deprecations(); len(got) != 1 {
		t.Errorf("deprecated settings %+v without either catalog, want the one that is gone", got)
	}
}

// Two settings do nothing, and whoever sets one expects something of it. The
// default of allowedClockSkewSeconds gets no notice, because the Helm chart writes
// it for everybody. No notice has the key in it, which is a secret.
func TestTheSettingsWithoutEffectAreDeprecated(t *testing.T) {
	const (
		apiKey = `configuration key "identityServiceApiKey" (IDENTITY_SERVICE_API_KEY) is deprecated and v1.0.0 does not start with it: it has no effect; delete this setting`
		skew   = `configuration key "allowedClockSkewSeconds" (ALLOWED_CLOCK_SKEW_SECONDS) is deprecated and v1.0.0 does not start with it: ` +
			`it has no effect, because a token is valid until its exp and not longer; delete this setting`
	)
	for name, tc := range map[string]struct {
		file, apiKey, skew string
		want               []Deprecation
	}{
		"both in the file": {
			file: "identityServiceApiKey: hunter2\nallowedClockSkewSeconds: 300\n",
			want: []Deprecation{{"identityServiceApiKey", apiKey}, {"allowedClockSkewSeconds", skew}},
		},
		"both in the environment": {
			apiKey: "hunter2", skew: "30",
			want: []Deprecation{{"identityServiceApiKey", apiKey}, {"allowedClockSkewSeconds", skew}},
		},
		"the default":   {file: "identityServiceApiKey: \"\"\nallowedClockSkewSeconds: 60\n"},
		"no skew":       {file: "allowedClockSkewSeconds: 0\n"},
		"empty entries": {file: "identityServiceApiKey:\nallowedClockSkewSeconds:\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cleanEnvironment(t)
			t.Setenv("IDENTITY_SERVICE_API_KEY", tc.apiKey)
			t.Setenv("ALLOWED_CLOCK_SKEW_SECONDS", tc.skew)
			cfg, err := LoadConfig(writeConfig(t, "port: 8181\n"+tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Deprecations(); !slices.Equal(got, tc.want) {
				t.Errorf("deprecated settings %+v, want %+v", got, tc.want)
			}
		})
	}
}
