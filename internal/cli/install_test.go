package cli

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

func mustProfile(t *testing.T, size string) installProfile {
	t.Helper()
	profile, err := installProfileFor(size)
	if err != nil {
		t.Fatalf("installProfileFor(%q): %v", size, err)
	}
	return profile
}

func envValue(t *testing.T, env, key string) string {
	t.Helper()
	for _, line := range strings.Split(env, "\n") {
		if value, ok := strings.CutPrefix(line, key+"="); ok {
			return value
		}
	}
	t.Fatalf("%s is not set in the generated .env", key)
	return ""
}

func TestInstallProfilesOnlyDevUsesStaticTokens(t *testing.T) {
	t.Parallel()
	for _, size := range []string{"dev", "small", "medium", "large"} {
		profile := mustProfile(t, size)
		if profile.Name != size {
			t.Errorf("profile %q is named %q", size, profile.Name)
		}
		if profile.DevAuth != (size == "dev") {
			t.Errorf("profile %q DevAuth = %v; only dev may ship static tokens", size, profile.DevAuth)
		}
	}
	if _, err := installProfileFor("huge"); err == nil {
		t.Error("an unknown size must be an error")
	}
	if got := mustProfile(t, "  SMALL "); got.Name != "small" {
		t.Errorf("size is trimmed and case-insensitive: got %q", got.Name)
	}
}

func TestDockerEnvForProductionCarriesNoDevCredentials(t *testing.T) {
	t.Parallel()
	opts := installOptions{
		Image: "ghcr.io/acme/codeq:1.0", IdentityServiceURL: "https://id.acme.io",
		WorkerJwksURL: "https://id.acme.io/jwks", WorkerIssuer: "https://id.acme.io", WebhookHmacSecret: "s3cret",
	}
	env := renderDockerInstallEnv(opts, mustProfile(t, "small"))

	for key, want := range map[string]string{
		"CODEQ_ENV": "prod", "CODEQ_IMAGE": opts.Image, "IDENTITY_SERVICE_URL": opts.IdentityServiceURL,
		"WORKER_JWKS_URL": opts.WorkerJwksURL, "WORKER_ISSUER": opts.WorkerIssuer, "WORKER_AUDIENCE": "codeq-worker",
		"WEBHOOK_HMAC_SECRET": "s3cret", "PRODUCER_AUTH_PROVIDER": "", "WORKER_AUTH_PROVIDER": "", "PERSISTENCE_PROVIDER": "pebble",
	} {
		if got := envValue(t, env, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if strings.Contains(env, "dev-token") {
		t.Error("a production .env must not contain the development token")
	}
}

func TestDockerEnvForDevUsesStaticAuth(t *testing.T) {
	t.Parallel()
	env := renderDockerInstallEnv(installOptions{Image: "codeq:dev", WorkerAudience: "custom"}, mustProfile(t, "dev"))
	if got := envValue(t, env, "CODEQ_ENV"); got != "dev" {
		t.Errorf("CODEQ_ENV = %q", got)
	}
	if got := envValue(t, env, "PRODUCER_AUTH_PROVIDER"); got != "static" {
		t.Errorf("PRODUCER_AUTH_PROVIDER = %q", got)
	}
	if got := envValue(t, env, "IDENTITY_SERVICE_URL"); got != "" {
		t.Errorf("IDENTITY_SERVICE_URL = %q, and nothing asks an identity provider for keys", got)
	}
	if got := envValue(t, env, "WORKER_AUDIENCE"); got != "custom" {
		t.Errorf("WORKER_AUDIENCE = %q, want the value the operator gave", got)
	}
}

// TestNoBundleHasAllowProducerAsWorker: the setting is gone, and an operator
// who installs a bundle should find nothing in it to delete. The development
// token is a worker's by its own scopes and event types.
func TestNoBundleHasAllowProducerAsWorker(t *testing.T) {
	t.Parallel()
	for _, size := range []string{"dev", "small", "medium", "large"} {
		opts, profile := installOptions{Image: "codeq:1"}, mustProfile(t, size)
		for file, content := range map[string]string{
			"compose.yaml": renderDockerInstallCompose(),
			".env":         renderDockerInstallEnv(opts, profile),
			"values.yaml":  renderHelmInstallValues(opts, profile),
		} {
			if strings.Contains(content, "ALLOW_PRODUCER_AS_WORKER") || strings.Contains(content, "allowProducerAsWorker") {
				t.Errorf("%s: %s has the setting that v0.7.0 removed", size, file)
			}
		}
	}
	dev := renderDockerInstallEnv(installOptions{Image: "codeq:dev"}, mustProfile(t, "dev"))
	var worker struct{ Token, Subject string }
	var producer struct{ Token, Subject string }
	for key, into := range map[string]any{"WORKER_AUTH_CONFIG": &worker, "PRODUCER_AUTH_CONFIG": &producer} {
		if err := json.Unmarshal([]byte(envValue(t, dev, key)), into); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	if worker.Token == "" || worker.Token != producer.Token {
		t.Errorf("the development tokens are %q for workers and %q for producers, want one token for both", worker.Token, producer.Token)
	}
}

func TestDockerBundleWritesPrivateFilesAndTheCommandToRun(t *testing.T) {
	t.Parallel()
	outDir := filepath.Join(t.TempDir(), "bundle")
	opts := installOptions{Target: "docker", OutputDir: outDir, Image: "codeq:1", Build: true, WebhookHmacSecret: "s3cret"}
	bundle, err := writeInstallBundle(opts, mustProfile(t, "medium"))
	if err != nil {
		t.Fatalf("writeInstallBundle: %v", err)
	}
	if len(bundle.Files) != 2 {
		t.Fatalf("files = %v, want compose.yaml and .env", bundle.Files)
	}
	for _, path := range bundle.Files {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %o, want 600: the bundle holds the webhook secret", path, perm)
		}
	}
	compose, err := os.ReadFile(filepath.Join(outDir, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(compose, &parsed); err != nil {
		t.Fatalf("generated compose.yaml is not valid YAML: %v", err)
	}
	if _, ok := parsed["services"]; !ok {
		t.Error("compose.yaml defines no services")
	}
	if got := shipped.StopGracePeriod(t, string(compose), "codeq"); got <= config.DefaultGracePeriodSeconds*time.Second {
		t.Errorf("Docker kills the server after %s, and it can take %d s to stop", got, config.DefaultGracePeriodSeconds)
	}
	if got := strings.Join(bundle.Command, " "); !strings.HasPrefix(got, "docker compose --env-file ") || !strings.HasSuffix(got, " up -d") {
		t.Errorf("command = %q", got)
	}
	if got := strings.Join(bundle.BuildCommand, " "); got != "docker build -t codeq:1 ." {
		t.Errorf("build command = %q, want the default build context", got)
	}
	if len(bundle.Warnings) != 1 || !strings.Contains(bundle.Warnings[0], "single-node") {
		t.Errorf("warnings = %v, want the single-node warning for a medium profile", bundle.Warnings)
	}
}

func TestHelmBundleWritesValidValuesAndTheHelmCommand(t *testing.T) {
	t.Parallel()
	outDir := t.TempDir()
	opts := installOptions{
		Target: "kubernetes", OutputDir: outDir, Release: "codeq", Namespace: "queues", Chart: "./helm/codeq",
		Image: "ghcr.io/acme/codeq:2.0", Domain: "codeq.acme.io", IdentityServiceURL: "https://id.acme.io",
		WorkerJwksURL: "https://id.acme.io/jwks", WorkerIssuer: "https://id.acme.io", WebhookHmacSecret: "s3cret",
	}
	bundle, err := writeInstallBundle(opts, mustProfile(t, "large"))
	if err != nil {
		t.Fatalf("writeInstallBundle: %v", err)
	}
	values, err := os.ReadFile(filepath.Join(outDir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(values, &parsed); err != nil {
		t.Fatalf("generated values.yaml is not valid YAML: %v\n%s", err, values)
	}
	if !strings.Contains(string(values), "codeq.acme.io") {
		t.Error("values.yaml does not mention the ingress domain")
	}
	if !strings.Contains(string(values), "ghcr.io/acme/codeq") {
		t.Error("values.yaml does not mention the image repository")
	}
	want := "helm upgrade --install codeq ./helm/codeq --namespace queues --create-namespace -f " + filepath.Join(outDir, "values.yaml")
	if got := strings.Join(bundle.Command, " "); got != want {
		t.Errorf("command = %q\nwant      %q", got, want)
	}

	// The nodes of a cluster replicate in plaintext, and the operator hears that the
	// values say so. A single node has no such port.
	raft, _ := parsed["config"].(map[string]any)["raft"].(map[string]any)
	if raft["allowInsecure"] != true || len(bundle.Warnings) != 1 || !strings.Contains(bundle.Warnings[0], "config.raft.allowInsecure") {
		t.Errorf("a cluster: config.raft = %v and the warnings %q, want allowInsecure and a word about it", raft, bundle.Warnings)
	}
	opts.OutputDir = t.TempDir()
	single, err := writeInstallBundle(opts, mustProfile(t, "small"))
	if err != nil {
		t.Fatalf("writeInstallBundle: %v", err)
	}
	values, err = os.ReadFile(filepath.Join(opts.OutputDir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(values), "allowInsecure") || len(single.Warnings) != 0 {
		t.Errorf("a single node: the warnings %q and the values\n%s\nwant neither to speak of Raft", single.Warnings, values)
	}
}

// A CLI of a release installs the chart of that release, which runs the image
// of that release. One that was built from a checkout installs what is there.
func TestTheHelmBundleBelongsToTheReleaseOfTheCLI(t *testing.T) {
	t.Cleanup(func() { buildinfo.Stamp("", "", "") })
	for version, want := range map[string]string{
		"0.8.0":                  "helm upgrade --install codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version 0.8.0 --namespace",
		"0.9.0-rc.1":             "helm upgrade --install codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version 0.9.0-rc.1 --namespace",
		"0.8.0-3-gabcdef0-dirty": "helm upgrade --install codeq ./helm/codeq --namespace",
		"":                       "helm upgrade --install codeq ./helm/codeq --namespace",
	} {
		buildinfo.Stamp(version, "", "")
		opts := installOptions{
			Target: "kubernetes", OutputDir: t.TempDir(), Release: "codeq", Namespace: "codeq",
			Chart: defaultChart(buildinfo.Get().Version),
		}
		bundle, err := writeInstallBundle(opts, mustProfile(t, "small"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(bundle.Command, " "); !strings.HasPrefix(got, want) {
			t.Errorf("version %q: command = %q\nwant %q", version, got, want)
		}
		values, err := os.ReadFile(bundle.Files[0])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(values), "image:") {
			t.Errorf("version %q: the values choose an image, and would keep it after an upgrade of the chart:\n%s", version, values)
		}
	}

	// A chart of the operator is used as it is.
	buildinfo.Stamp("0.8.0", "", "")
	opts := installOptions{Target: "kubernetes", OutputDir: t.TempDir(), Release: "codeq", Namespace: "codeq", Chart: "oci://registry.example.com/codeq"}
	bundle, err := writeInstallBundle(opts, mustProfile(t, "small"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(bundle.Command, " "); strings.Contains(got, "--version") {
		t.Errorf("command = %q, with a version that is not of this chart", got)
	}
}

func TestTheImageOfAHelmBundle(t *testing.T) {
	t.Parallel()
	for image, want := range map[string]map[string]string{
		"":                               nil,
		"ghcr.io/acme/codeq:2.0":         {"repository": "ghcr.io/acme/codeq", "tag": "2.0"},
		"ghcr.io/acme/codeq@sha256:abcd": {"repository": "ghcr.io/acme/codeq", "digest": "sha256:abcd"},
	} {
		var values struct {
			Image map[string]string `yaml:"image"`
		}
		if err := yaml.Unmarshal([]byte(renderHelmInstallValues(installOptions{Image: image}, mustProfile(t, "small"))), &values); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(values.Image, want) {
			t.Errorf("--image %q gives the values %v, want %v", image, values.Image, want)
		}
	}
	// Docker has no chart that knows the image.
	if got := envValue(t, renderDockerInstallEnv(installOptions{}, mustProfile(t, "dev")), "CODEQ_IMAGE"); got != publishedImage {
		t.Errorf("CODEQ_IMAGE = %q, want %q", got, publishedImage)
	}
}

func TestExecuteIsRefusedWithPlaceholderProductionSettings(t *testing.T) {
	t.Parallel()
	small := mustProfile(t, "small")
	placeholder := installOptions{Target: "docker", IdentityServiceURL: "https://identity.example.com", WorkerJwksURL: "", WorkerIssuer: "https://issuer.example.com"}
	err := validateExecutableInstall(placeholder, small)
	if err == nil {
		t.Fatal("--execute with placeholder identity settings must be refused")
	}
	for _, flag := range []string{"--identity-service-url", "--worker-jwks-url", "--worker-issuer"} {
		if !strings.Contains(err.Error(), flag) {
			t.Errorf("error %q does not name %s", err, flag)
		}
	}

	if err := validateExecutableInstall(placeholder, mustProfile(t, "dev")); err != nil {
		t.Errorf("the dev profile uses static auth and needs no identity settings: %v", err)
	}

	real := installOptions{Target: "docker", IdentityServiceURL: "https://id.acme.io", WorkerJwksURL: "https://id.acme.io/jwks", WorkerIssuer: "https://id.acme.io"}
	if err := validateExecutableInstall(real, small); err != nil {
		t.Errorf("real settings must be accepted: %v", err)
	}

	missingChart := real
	missingChart.Target, missingChart.Chart = "kubernetes", filepath.Join(t.TempDir(), "no-chart")
	if err := validateExecutableInstall(missingChart, small); err == nil || !strings.Contains(err.Error(), "helm chart not found") {
		t.Errorf("a local chart path without Chart.yaml must be refused, got %v", err)
	}
}

func TestRandomHexIsHexOfTheRequestedLength(t *testing.T) {
	t.Parallel()
	a, err := randomHex(16)
	if err != nil || len(a) != 32 {
		t.Fatalf("randomHex(16) = %q, %v", a, err)
	}
	if strings.Trim(a, "0123456789abcdef") != "" {
		t.Errorf("randomHex returned non-hex characters: %q", a)
	}
	if b, _ := randomHex(16); a == b {
		t.Error("two generated secrets are identical")
	}
}
