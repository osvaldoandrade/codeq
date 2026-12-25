package cli

import (
	"strings"
	"testing"
)

// The install command prints shell commands for the operator to run, so an
// argument with metacharacters must come out as one shell word.
func TestShellQuoteKeepsEachArgumentOneWord(t *testing.T) {
	t.Parallel()
	tests := []struct{ arg, want string }{
		{"", "''"},
		{"plain-arg_1.0", "plain-arg_1.0"},
		{"two words", "'two words'"},
		{"$(rm -rf /)", "'$(rm -rf /)'"},
		{"it's", `'it'"'"'s'`},
	}
	for _, tt := range tests {
		if got := shellQuote(tt.arg); got != tt.want {
			t.Errorf("shellQuote(%q) = %q, want %q", tt.arg, got, tt.want)
		}
	}
	if got := shellJoin([]string{"helm", "install", "my release"}); got != "helm install 'my release'" {
		t.Errorf("shellJoin = %q", got)
	}
}

func TestSplitImageRefSeparatesRepositoryFromTagOrDigest(t *testing.T) {
	t.Parallel()
	tests := []struct{ image, repository, tag, digest string }{
		{"codeq", "codeq", "latest", ""},
		{"ghcr.io/acme/codeq:1.2.3", "ghcr.io/acme/codeq", "1.2.3", ""},
		{" localhost:5000/codeq ", "localhost:5000/codeq", "latest", ""},
		{"localhost:5000/codeq:dev", "localhost:5000/codeq", "dev", ""},
		{"ghcr.io/acme/codeq@sha256:abc", "ghcr.io/acme/codeq", "", "sha256:abc"},
		{"localhost:5000/codeq:1.2.3@sha256:abc", "localhost:5000/codeq", "", "sha256:abc"},
	}
	for _, tt := range tests {
		repository, tag, digest := splitImageRef(tt.image)
		if repository != tt.repository || tag != tt.tag || digest != tt.digest {
			t.Errorf("splitImageRef(%q) = %q, %q, %q; want %q, %q, %q", tt.image, repository, tag, digest, tt.repository, tt.tag, tt.digest)
		}
	}
}

func TestNormalizeInstallTargetMapsAliases(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"": "docker", "Docker": "docker", "compose": "docker", "docker-compose": "docker",
		"k8s": "kubernetes", "HELM": "kubernetes", "nomad": "nomad",
	}
	for target, want := range tests {
		if got := normalizeInstallTarget(target); got != want {
			t.Errorf("normalizeInstallTarget(%q) = %q, want %q", target, got, want)
		}
	}
}

// A value written to a .env file must stay on its own line: a newline in it
// would let the value define further variables.
func TestEnvKVStripsLineBreaks(t *testing.T) {
	t.Parallel()
	if got := envKV("TOKEN", "abc\r\nADMIN=true"); got != "TOKEN=abcADMIN=true" {
		t.Errorf("envKV = %q", got)
	}
}

func TestIsLocalChart(t *testing.T) {
	t.Parallel()
	for chart, want := range map[string]bool{"": false, "./helm/codeq": true, "/abs/chart": true, "oci://ghcr.io/x": false, "codeq/codeq": false} {
		if got := isLocalChart(chart); got != want {
			t.Errorf("isLocalChart(%q) = %v, want %v", chart, got, want)
		}
	}
}

func TestRenderTemplateSubstitutesAndRejectsUnknownNames(t *testing.T) {
	t.Parallel()
	vars := map[string]string{"email": "a@b.c", "password": "s3cret"}
	got, err := renderTemplate(`{"email":"{{email}}","password":"{{password}}"}`, vars)
	if err != nil || got != `{"email":"a@b.c","password":"s3cret"}` {
		t.Fatalf("renderTemplate = %q, %v", got, err)
	}
	if _, err := renderTemplate("   ", vars); err == nil {
		t.Error("an empty template must be an error")
	}
	if _, err := renderTemplate("{{unknown}}", vars); err == nil {
		t.Error("a template naming an unknown variable must be an error")
	}
}

func TestExtractTokenWalksTheConfiguredPath(t *testing.T) {
	t.Parallel()
	body := []byte(`{"idToken":"top","data":{"token":"nested","empty":" ","n":1}}`)
	for path, want := range map[string]string{"idToken": "top", "data.token": "nested", ".data..token": "nested"} {
		if got, err := extractToken(body, path); err != nil || got != want {
			t.Errorf("extractToken(%q) = %q, %v; want %q", path, got, err, want)
		}
	}
	for _, path := range []string{"missing", "idToken.deeper", "data.empty", "data.n", "data"} {
		if got, err := extractToken(body, path); err == nil {
			t.Errorf("extractToken(%q) = %q, want an error", path, got)
		}
	}
	if _, err := extractToken([]byte("not json"), "idToken"); err == nil {
		t.Error("a non-JSON body must be an error")
	}
}

func TestResolveProfileNamePrecedence(t *testing.T) {
	cfg := cliConfig{CurrentProfile: "saved"}
	t.Setenv("CODEQ_PROFILE", "")
	if got := resolveProfileName("", cliConfig{}); got != "default" {
		t.Errorf("no flag, env or saved profile: got %q, want default", got)
	}
	if got := resolveProfileName("", cfg); got != "saved" {
		t.Errorf("saved profile: got %q", got)
	}
	t.Setenv("CODEQ_PROFILE", "from-env")
	if got := resolveProfileName("", cfg); got != "from-env" {
		t.Errorf("env beats the saved profile: got %q", got)
	}
	if got := resolveProfileName(" from-flag ", cfg); got != "from-flag" {
		t.Errorf("flag beats env: got %q", got)
	}
}

func TestProfileFromEmail(t *testing.T) {
	t.Parallel()
	if got := profileFromEmail(""); got != "default" {
		t.Errorf("profileFromEmail of an empty address = %q, want default", got)
	}
	const padded = "  Ana.Silva@Example.com  "
	if got := profileFromEmail(padded); got != "ana_silva_example_com" {
		t.Errorf("profileFromEmail(%q) = %q", padded, got)
	}
}

func TestSplitEventsDropsBlanks(t *testing.T) {
	t.Parallel()
	if got := strings.Join(splitEvents(" a, ,b,,c "), "|"); got != "a|b|c" {
		t.Errorf("splitEvents = %q", got)
	}
	if got := splitEvents(" , "); got != nil {
		t.Errorf("splitEvents of blanks = %v, want nil", got)
	}
}

// Admin mode defaults to on only for a local server, so a hostname that merely
// starts with "localhost" must not count as local.
func TestIsLocalURL(t *testing.T) {
	t.Parallel()
	tests := map[string]bool{
		"http://localhost:8080": true, "http://127.0.0.1": true, "https://LOCALHOST/x": true,
		"http://localhost.evil.example": false, "https://codeq.example.com": false, "://bad": false,
	}
	for raw, want := range tests {
		if got := isLocalURL(raw); got != want {
			t.Errorf("isLocalURL(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestMaskTokenNeverShowsAShortToken(t *testing.T) {
	t.Parallel()
	tests := map[string]string{"": "<unset>", "   ": "<unset>", "12345678": "****", "abcd1234wxyz": "abcd...wxyz"}
	for token, want := range tests {
		if got := maskToken(token); got != want {
			t.Errorf("maskToken(%q) = %q, want %q", token, got, want)
		}
	}
}

func TestSmallHelpers(t *testing.T) {
	if got := producerAuthToken(" ", "worker"); got != "worker" {
		t.Errorf("producerAuthToken falls back to the worker token: got %q", got)
	}
	if got := producerAuthToken("producer", "worker"); got != "producer" {
		t.Errorf("producerAuthToken prefers the producer token: got %q", got)
	}
	if got := firstNonEmpty("", " ", "x", "y"); got != "x" {
		t.Errorf("firstNonEmpty = %q", got)
	}
	if got := emptyOr(" ", "fallback"); got != "fallback" {
		t.Errorf("emptyOr = %q", got)
	}
	t.Setenv("CODEQ_TEST_BOOL", "")
	if !getenvBool("CODEQ_TEST_BOOL", true) {
		t.Error("an unset variable must yield the default")
	}
	t.Setenv("CODEQ_TEST_BOOL", "YES")
	if !getenvBool("CODEQ_TEST_BOOL", false) {
		t.Error(`"YES" must parse as true`)
	}
	t.Setenv("CODEQ_TEST_BOOL", "0")
	if getenvBool("CODEQ_TEST_BOOL", true) {
		t.Error(`"0" must parse as false`)
	}
}
