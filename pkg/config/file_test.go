package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// writeConfig writes body as a configuration file and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codeq.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// errorsOf returns every error of type E joined in err, in order.
func errorsOf[E error](err error) []E {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		var all []E
		for _, inner := range joined.Unwrap() {
			all = append(all, errorsOf[E](inner)...)
		}
		return all
	}
	var found E
	if errors.As(err, &found) {
		return []E{found}
	}
	return nil
}

// invalidKeys returns the settings Validate refuses in cfg.
func invalidKeys(cfg *Config) []string {
	var keys []string
	for _, invalid := range errorsOf[*ValueError](cfg.Validate()) {
		keys = append(keys, invalid.Key)
	}
	return keys
}

// loaders are the two ways a configuration file is loaded.
var loaders = map[string]func(string) (*Config, error){
	"LoadConfig":         LoadConfig,
	"LoadConfigOptional": LoadConfigOptional,
}

func TestLoadAcceptsACleanConfiguration(t *testing.T) {
	documents := map[string]string{
		"typical": `
port: 8080
env: dev
persistenceProvider: pebble
raft:
  enabled: true
  selfId: node-1
  bindAddr: 10.0.0.1:7000
  peers:
    node-1: 10.0.0.1:7000
rateLimit:
  producer:
    requestsPerMinute: 1000
storage:
  admissionMaxUsedFraction: 0.9
`,
		"empty file":   "",
		"comment only": "# nothing set\n",
		"separators":   "---\nport: 8080\n---\n",
	}
	for name, document := range documents {
		for loaderName, load := range loaders {
			t.Run(name+"/"+loaderName, func(t *testing.T) {
				cfg, err := load(writeConfig(t, document))
				if err != nil || cfg == nil {
					t.Fatalf("clean configuration refused: %v", err)
				}
			})
		}
	}
	if cfg, err := LoadConfigOptional(""); err != nil || cfg == nil {
		t.Fatalf("no file and a clean environment refused: %v", err)
	}
}

func TestLoadRefusesAnUnknownKey(t *testing.T) {
	documents := map[string]struct {
		document string
		key      string
		line     int
	}{
		"top level":       {"port: 8080\nprot: 9090\n", "prot", 2},
		"wrong case":      {"loglevel: debug\n", "loglevel", 1},
		"nested":          {"raft:\n  enabled: false\n  selfID: a\n", "raft.selfID", 3},
		"nested twice":    {"rateLimit:\n  worker:\n    burst: 5\n", "rateLimit.worker.burst", 3},
		"holds a mapping": {"port: 8080\nauth:\n  jwt:\n    issuer: x\n", "auth", 2},
		"in an alias":     {"rateLimit:\n  producer: &bucket\n    burst: 5\n  worker: *bucket\n", "rateLimit.producer.burst", 3},
		"in a merge":      {"rateLimit:\n  producer:\n    <<: {burst: 5}\n", "rateLimit.producer.burst", 3},
		"not a word":      {"8080: port\n", "8080", 1},
	}
	for name, c := range documents {
		for loaderName, load := range loaders {
			t.Run(name+"/"+loaderName, func(t *testing.T) {
				path := writeConfig(t, c.document)
				cfg, err := load(path)
				if cfg != nil {
					t.Fatalf("a configuration with an unknown key was loaded: %+v", cfg)
				}
				unknown := errorsOf[*UnknownKeyError](err)
				if len(unknown) == 0 {
					t.Fatalf("error = %v, want an UnknownKeyError", err)
				}
				if want := (UnknownKeyError{Key: c.key, File: path, Line: c.line}); *unknown[0] != want {
					t.Errorf("unknown key = %+v, want %+v", *unknown[0], want)
				}
				if message := fmt.Sprintf("%s: line %d: unknown key %q", path, c.line, c.key); !strings.Contains(err.Error(), message) {
					t.Errorf("message = %q, want it to contain %q", err, message)
				}
			})
		}
	}
}

// Two groups can share a mapping. A key that is wrong in it is wrong in both.
func TestAnUnknownKeyIsReportedOncePerSetting(t *testing.T) {
	_, errs := parseFile("codeq.yml", []byte(`
rateLimit:
  producer: &bucket
    burst: 5
  worker: *bucket
  webhook:
    <<: [*bucket, *bucket]
    burst: 6
`))
	var keys []string
	for _, err := range errorsOf[*UnknownKeyError](errors.Join(errs...)) {
		keys = append(keys, err.Key)
	}
	want := []string{"rateLimit.producer.burst", "rateLimit.worker.burst", "rateLimit.webhook.burst"}
	if !slices.Equal(keys, want) {
		t.Errorf("unknown keys = %v, want %v", keys, want)
	}
}

// An operator fixes a file once: whatever is wrong with it and with the
// environment is in one error, one line each.
func TestLoadReportsEveryMistakeAtOnce(t *testing.T) {
	t.Setenv("PORT", "80a80")
	t.Setenv("RAFT_ENABLED", "on")
	path := writeConfig(t, `
prot: 9090
defaultLeaseSeconds: soon
raft:
  selfID: a
  bootstrap: maybe
persistenceConfig: 5
---
port: 9090
`)
	_, err := LoadConfig(path)
	want := []string{
		path + `: line 2: unknown key "prot"`,
		path + `: line 5: unknown key "raft.selfID"`,
		path + ": line 3: cannot unmarshal !!str `soon` into int",
		path + ": line 6: cannot unmarshal !!str `maybe` into bool",
		path + ": line 7: want a mapping, or a string that holds JSON",
		path + ": line 9: a second YAML document; the configuration is one document",
		`environment variable PORT: "80a80" is not a whole number`,
		`environment variable RAFT_ENABLED: "on" is not a boolean`,
	}
	lines := strings.Split(fmt.Sprint(err), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d:\n%v", len(lines), len(want), err)
	}
	for i := range want {
		if !strings.HasPrefix(lines[i], want[i]) {
			t.Errorf("line %d = %q, want %q", i+1, lines[i], want[i])
		}
	}
}

func TestLoadReportsWhatIsWrongWithTheFile(t *testing.T) {
	for name, c := range map[string]struct{ document, problem string }{
		"broken syntax":     {"port: 8080\n  bad: indentation\n", "line 2: "},
		"a tab":             {"raft:\n\tenabled: true\n", "line 2: "},
		"a number expected": {"raft:\n  heartbeatMS: fast\n", "line 2: cannot unmarshal !!str `fast` into int"},
		"a list expected":   {"raft: [a]\n", "line 1: cannot unmarshal !!seq"},
		"no mapping at all": {"just text\n", "line 1: cannot unmarshal !!str"},
		"a key given twice": {"port: 1\nenv: dev\nport: 2\n", `line 3: mapping key "port" already defined at line 1`},
		"a second document": {"port: 1\n---\nport: 2\n", "line 3: a second YAML document"},
		"broken after it":   {"port: 1\n---\nport: [\n", "line "},
		"a cyclic anchor":   {"raft: &r\n  <<: *r\n", "anchor 'r' value contains itself"},
		// The decoder gives up on a mapping with a repeated key before it
		// looks inside, so only the check of the keys meets this anchor.
		"a cycle it does not see": {"port: 1\nport: 2\nraft: &r\n  <<: *r\n", `line 2: mapping key "port"`},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, c.document)
			cfg, err := LoadConfig(path)
			found := errorsOf[*FileError](err)
			if cfg != nil || len(found) != 1 {
				t.Fatalf("got %v, %v; want one FileError", cfg, err)
			}
			if found[0].File != path || !strings.HasPrefix(found[0].Problem, c.problem) {
				t.Errorf("error = %+v, want file %s and problem %q", found[0], path, c.problem)
			}
		})
	}
}

// The keys of a mapping that is merged into itself many times over are
// looked at once, not once per path to them.
func TestTheKeyCheckIsNotExponential(t *testing.T) {
	var document strings.Builder
	document.WriteString("l0: &l0 {deepest: 1}\n")
	const levels = 60
	for level := 1; level <= levels; level++ {
		fmt.Fprintf(&document, "l%d: &l%d {<<: [*l%d, *l%d]}\n", level, level, level-1, level-1)
	}
	fmt.Fprintf(&document, "<<: *l%d\n", levels)
	var tree yaml.Node
	if err := yaml.Unmarshal([]byte(document.String()), &tree); err != nil {
		t.Fatal(err)
	}
	errs := checkKeys("codeq.yml", &tree, reflect.TypeFor[file]())
	last := errs[len(errs)-1].Error()
	if len(errs) != levels+2 || !strings.Contains(last, `"deepest"`) {
		t.Errorf("got %d errors, the last %q; want one per level and one for the key they all merge in", len(errs), last)
	}
}

// blocks are the settings that hold JSON, and where Config keeps each.
var blocks = map[string]struct {
	variable string
	get      func(*Config) json.RawMessage
}{
	"persistenceConfig":  {"PERSISTENCE_CONFIG", func(c *Config) json.RawMessage { return c.PersistenceConfig }},
	"producerAuthConfig": {"PRODUCER_AUTH_CONFIG", func(c *Config) json.RawMessage { return c.ProducerAuthConfig }},
	"workerAuthConfig":   {"WORKER_AUTH_CONFIG", func(c *Config) json.RawMessage { return c.WorkerAuthConfig }},
}

func sameJSON(t *testing.T, got json.RawMessage, want string) bool {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("the wanted JSON %s: %v", want, err)
	}
	return json.Unmarshal(got, &g) == nil && reflect.DeepEqual(g, w)
}

func TestABlockIsAMappingOrAStringOfJSON(t *testing.T) {
	const want = `{"path":"/data","numShards":4,"scopes":["a","b"],"raw":{"role":"ADMIN"}}`
	forms := map[string]string{
		"mapping":        "\n  path: /data\n  numShards: 4\n  scopes: [a, b]\n  raw:\n    role: ADMIN\n",
		"flow mapping":   ` {path: /data, "numShards": 4, scopes: [a, b], raw: {role: ADMIN}}` + "\n",
		"JSON as it is":  " " + want + "\n",
		"JSON string":    " '" + want + "'\n",
		"literal string": " |\n  " + want + "\n",
		"alias":          " *shared\nrateLimit: {}\n",
		"merge":          "\n  <<: {path: /data, numShards: 1}\n  numShards: 4\n  scopes: [a, b]\n  raw: {role: ADMIN}\n",
	}
	for key, block := range blocks {
		for name, form := range forms {
			t.Run(key+"/"+name, func(t *testing.T) {
				document := key + ":" + form
				if name == "alias" {
					other := "workerAuthConfig"
					if key == other {
						other = "producerAuthConfig"
					}
					document = other + ": &shared " + want + "\n" + document
				}
				cfg, err := LoadConfig(writeConfig(t, document))
				if err != nil {
					t.Fatalf("LoadConfig: %v\n%s", err, document)
				}
				if got := block.get(cfg); !sameJSON(t, got, want) {
					t.Errorf("%s = %s, want %s", key, got, want)
				}
			})
		}
	}
}

func TestAnEmptyBlockIsNotSet(t *testing.T) {
	for name, form := range map[string]string{"null": "", "empty string": ` ""`, "blank string": ` "  "`} {
		cfg, err := LoadConfig(writeConfig(t, "persistenceConfig:"+form+"\nworkerAuthConfig:"+form+"\n"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := string(cfg.PersistenceConfig); got != `{"path":"/var/lib/codeq/pebble"}` {
			t.Errorf("%s: persistenceConfig = %s, want the default", name, got)
		}
		if cfg.WorkerAuthConfig != nil {
			t.Errorf("%s: workerAuthConfig = %s, want none", name, cfg.WorkerAuthConfig)
		}
	}
}

// YAML gives a meaning to words that are only text to a provider. A token
// must arrive as it is written, whatever it looks like.
func TestABlockKeepsDatesAndKeysAsTheyAreWritten(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `
workerAuthConfig:
  token: 2026-01-02
  keys:
    12345: {subject: a}
    0x1F: {subject: b}
    true: {subject: c}
    2026-01-02: {subject: d}
  list: [2026-01-02 10:00:00, plain]
  number: 12
  flag: true
`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"token":"2026-01-02","keys":{"12345":{"subject":"a"},"0x1F":{"subject":"b"},"true":{"subject":"c"},"2026-01-02":{"subject":"d"}},"list":["2026-01-02 10:00:00","plain"],"number":12,"flag":true}`
	if !sameJSON(t, cfg.WorkerAuthConfig, want) {
		t.Errorf("workerAuthConfig = %s\nwant %s", cfg.WorkerAuthConfig, want)
	}
}

func TestABlockInAnotherFormIsRefused(t *testing.T) {
	const secret = "hunter2"
	for name, form := range map[string]string{
		"a list":            " [" + secret + "]",
		"a number":          " 5",
		"a boolean":         " true",
		"not JSON":          " " + secret,
		"broken JSON":       ` '{"token":"` + secret + `"'`,
		"text after JSON":   ` '{} ` + secret + `'`,
		"a key given twice": "\n  token: " + secret + "\n  token: " + secret,
	} {
		for key := range blocks {
			t.Run(key+"/"+name, func(t *testing.T) {
				path := writeConfig(t, "port: 8080\n"+key+":"+form+"\n")
				_, err := LoadConfig(path)
				found := errorsOf[*FileError](err)
				if len(found) != 1 || !strings.HasPrefix(found[0].Problem, "line ") {
					t.Fatalf("error = %v, want one FileError with its line", err)
				}
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the error repeats the value of the setting: %v", err)
				}
			})
		}
	}
}

// PERSISTENCE_CONFIG replaces the block of the file as a whole, as it always
// did, and so do the two of the auth providers.
func TestTheVariableOfABlockWinsOverTheFile(t *testing.T) {
	for key, block := range blocks {
		t.Run(key, func(t *testing.T) {
			t.Setenv(block.variable, `{"path":"/from/env"}`)
			cfg, err := LoadConfig(writeConfig(t, key+":\n  path: /from/file\n  numShards: 4\n"))
			if err != nil {
				t.Fatal(err)
			}
			if got := block.get(cfg); !sameJSON(t, got, `{"path":"/from/env"}`) {
				t.Errorf("%s = %s, want what the variable holds and nothing of the file", key, got)
			}
		})
	}
}

// everyKey writes a document that sets every setting below t to nothing.
func everyKey(document *strings.Builder, t reflect.Type, indent string) {
	settings := settingsOf(t)
	for _, key := range sortedKeys(settings) {
		fmt.Fprintf(document, "%s%s:\n", indent, key)
		if setting := settings[key]; setting.Kind() == reflect.Struct {
			everyKey(document, setting, indent+"  ")
		}
	}
}

func sortedKeys(settings map[string]reflect.Type) []string {
	keys := make([]string, 0, len(settings))
	for key := range settings {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// The loader names an unknown key itself because the decoder cannot say where
// one belongs. The two must mean the same by a known key: a setting added to
// Config is known to both, and nothing else is.
func TestTheKeyCheckAgreesWithTheDecoder(t *testing.T) {
	strict := func(document string) error {
		decoder := yaml.NewDecoder(bytes.NewReader([]byte(document)))
		decoder.KnownFields(true)
		return decoder.Decode(new(file))
	}
	check := func(document string) []error {
		var tree yaml.Node
		if err := yaml.Unmarshal([]byte(document), &tree); err != nil {
			t.Fatal(err)
		}
		return checkKeys("codeq.yml", &tree, reflect.TypeFor[file]())
	}

	var all strings.Builder
	everyKey(&all, reflect.TypeFor[file](), "")
	lines := strings.SplitAfter(strings.TrimSpace(all.String())+"\n", "\n")
	lines = lines[:len(lines)-1]
	if len(lines) < 70 {
		t.Fatalf("only %d settings were found:\n%s", len(lines), all.String())
	}
	if err := strict(all.String()); err != nil {
		t.Errorf("the decoder refuses a setting the check knows: %v", err)
	}
	if errs := check(all.String()); len(errs) != 0 {
		t.Errorf("the check refuses its own settings: %v", errs)
	}
	for i, line := range lines {
		wrong := slices.Clone(lines)
		wrong[i] = strings.Replace(line, ":", "X:", 1)
		document := strings.Join(wrong, "")
		if errs := check(document); len(errs) != 1 {
			t.Errorf("%q: the check reports %v, want one error", strings.TrimSpace(wrong[i]), errs)
		}
		if strict(document) == nil {
			t.Errorf("%q: the decoder accepts it", strings.TrimSpace(wrong[i]))
		}
	}
}

// The check follows mappings into structs, which is all Config has. Should a
// setting come that is a list of mappings, a key in it is out of its reach and
// the decoder, which is strict too, still refuses the file.
func TestTheDecoderHasTheLastWord(t *testing.T) {
	var settings struct {
		Rules []struct {
			Host string `yaml:"host"`
		} `yaml:"rules"`
	}
	errs, usable := decodeStrict("codeq.yml", []byte("rules:\n  - host: a\n  - hots: b\n"), &settings)
	var found *FileError
	if !usable || len(errs) != 1 || !errors.As(errs[0], &found) || !strings.HasPrefix(found.Problem, "line 3: field hots not found") {
		t.Errorf("errors = %v, usable %v; want the one of the decoder", errs, usable)
	}
}

// Without a tag yaml.v3 would name the setting after the field, in lower
// case, which is how a key nobody meant gets into a file.
func TestEverySettingHasAYAMLTag(t *testing.T) {
	var walk func(t *testing.T, s reflect.Type)
	walk = func(t *testing.T, s reflect.Type) {
		t.Helper()
		for i := range s.NumField() {
			field := s.Field(i)
			if field.Tag.Get("yaml") == "" {
				t.Errorf("%s.%s has no yaml tag", s.Name(), field.Name)
			}
			if field.Type.Kind() == reflect.Struct {
				walk(t, field.Type)
			}
		}
	}
	walk(t, reflect.TypeFor[file]())
}
