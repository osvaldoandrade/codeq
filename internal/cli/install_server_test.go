package cli

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/server"
)

// A bundle is what an operator installs without looking inside, so each one
// is read here as its tool would read it and given to the server.

// installSizes are the sizes of codeq install and what the server has to make
// of each.
var installSizes = map[string]map[string]any{
	"dev":    {"env": "dev", "logLevel": "debug", "requeueInspectLimit": 200, "producerAuthProvider": "static", "workerAuthProvider": "static"},
	"small":  {"env": "prod", "logLevel": "info", "requeueInspectLimit": 200, "producerAuthProvider": "jwks", "workerAuthProvider": "jwks"},
	"medium": {"env": "prod", "logLevel": "info", "requeueInspectLimit": 500, "producerAuthProvider": "jwks", "workerAuthProvider": "jwks"},
	"large":  {"env": "prod", "logLevel": "info", "requeueInspectLimit": 1000, "producerAuthProvider": "jwks", "workerAuthProvider": "jwks"},
}

// bundle runs codeq install with args and returns the content of the file it
// wrote under the given names.
func bundle(t *testing.T, args []string, names ...string) []string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bundle")
	if err := run(t, append([]string{"install", "--no-prompt", "--output-dir", dir}, args...)...); err != nil {
		t.Fatalf("codeq install: %v", err)
	}
	files := make([]string, len(names))
	for i, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		files[i] = string(data)
	}
	return files
}

// expectServer fails the test unless the server accepts env and runs with the
// wanted settings.
func expectServer(t *testing.T, env map[string]string, want map[string]any) {
	t.Helper()
	for name, value := range env {
		t.Setenv(name, value)
	}
	var out bytes.Buffer
	if err := server.Validate(&out); err != nil {
		t.Fatalf("the server refuses the bundle:\n%v", err)
	}
	var got map[string]any
	if err := yaml.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v", key, got[key], value)
		}
	}
	// The server opens a stream only when it is told to, and an operator who installs codeQ
	// does not have to know that.
	if got["workerStreamAddr"] != ":9091" || got["producerStreamAddr"] != ":9092" {
		t.Errorf("the server takes workers on %q and producers on %q, want :9091 and :9092", got["workerStreamAddr"], got["producerStreamAddr"])
	}
	// What codeQ installs has no setting that the operator should delete.
	cfg, err := config.LoadConfigOptional(os.Getenv("CODEQ_CONFIG_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	if old := cfg.Deprecations(); len(old) != 0 {
		t.Errorf("the bundle has deprecated settings: %+v", old)
	}
	// Nor one that would keep the default of Raft from an operator who adds Raft.
	cfg.Raft.Enabled = true
	if storage, err := cfg.Pebble(); err != nil || !storage.FsyncOnCommit {
		t.Errorf("with Raft the bundle runs with fsyncOnCommit %t, %v; want true", storage.FsyncOnCommit, err)
	}
	// Only a development stack posts to receivers next to it.
	webhooks, _ := got["webhooks"].(map[string]any)
	if deny := got["env"] != "dev"; webhooks["denyPrivateNetworks"] != deny {
		t.Errorf("webhooks = %v, want denyPrivateNetworks %v in %v", webhooks, deny, got["env"])
	}
}

func TestEveryDockerBundleConfiguresTheServer(t *testing.T) {
	for size, want := range installSizes {
		t.Run(size, func(t *testing.T) {
			files := bundle(t, []string{"--target", "docker", "--size", size}, "compose.yaml", ".env")
			vars := shipped.DotEnv(files[1])
			env := shipped.Compose(t, files[0], "codeq", vars)
			if env["CODEQ_ENV"] != want["env"] {
				t.Errorf("CODEQ_ENV = %q, want %q", env["CODEQ_ENV"], want["env"])
			}
			expectServer(t, env, want)
			// Another program on the machine can have a port, and then .env names a free one.
			vars["CODEQ_PORT"], vars["CODEQ_WORKER_STREAM_PORT"], vars["CODEQ_PRODUCER_STREAM_PORT"] = "80", "19091", "19092"
			if got, want := shipped.Published(t, files[0], "codeq", vars), map[string]string{"8080": "80", "9091": "19091", "9092": "19092"}; !maps.Equal(got, want) {
				t.Errorf("the bundle publishes %v, want %v", got, want)
			}
		})
	}
}

// signedTokens is the value that the chart cannot do without: who signs the tokens of
// producers.
const signedTokens = "config.identityServiceUrl=https://issuer.example.com"

// renderChart returns what helm would send to Kubernetes for the chart. It
// skips the test where helm is not installed, except in CI.
func renderChart(t *testing.T, args ...string) string {
	t.Helper()
	return renderRelease(t, "codeq", args...)
}

// renderRelease is renderChart for a release with another name.
func renderRelease(t *testing.T, release string, args ...string) string {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("helm is needed to check the chart: %v", err)
		}
		t.Skip("helm is not installed; the chart is not checked")
	}
	rendered, err := exec.CommandContext(t.Context(), helm, append([]string{"template", release, shipped.Path("helm", "codeq")}, args...)...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		t.Fatalf("helm template: %v\n%s", err, exit.Stderr)
	}
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	return string(rendered)
}

// Helm deletes what a release no longer has, and the claim holds the tasks and
// the results.
func TestHelmKeepsTheVolumesOfTheChart(t *testing.T) {
	kept := map[string]string{}
	manifests := yaml.NewDecoder(strings.NewReader(renderChart(t, "--set", signedTokens)))
	for {
		var object struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name        string            `yaml:"name"`
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"metadata"`
		}
		if err := manifests.Decode(&object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if object.Kind == "PersistentVolumeClaim" {
			kept[object.Metadata.Name] = object.Metadata.Annotations["helm.sh/resource-policy"]
		}
	}
	if want := map[string]string{"codeq-pebble": "keep"}; !maps.Equal(kept, want) {
		t.Errorf("the resource policy of the volume claims is %v, want %v", kept, want)
	}
}

// helmNodes are the nodes of codeQ that each size installs with Helm.
var helmNodes = map[string]int{"dev": 1, "small": 1, "medium": 3, "large": 5}

func TestEveryHelmBundleConfiguresTheServer(t *testing.T) {
	for size, want := range installSizes {
		t.Run(size, func(t *testing.T) {
			values := filepath.Join(t.TempDir(), "values.yaml")
			if err := os.WriteFile(values, []byte(bundle(t, []string{"--target", "kubernetes", "--size", size}, "values.yaml")[0]), 0o600); err != nil {
				t.Fatal(err)
			}
			pods := shipped.Pods(t, renderChart(t, "-f", values))
			if len(pods) != helmNodes[size] {
				t.Errorf("%s has %d nodes, want %d", size, len(pods), helmNodes[size])
			}
			for name, env := range pods {
				t.Run(name, func(t *testing.T) { expectServer(t, env, want) })
			}
		})
	}
}

// The audience of the producer tokens depends on who issues them, like the
// one of the workers.
func TestTheProducerAudienceOfABundle(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"default": {nil, "codeq-producer"},
		"flag":    {[]string{"--identity-audience", "my-producers"}, "my-producers"},
	} {
		t.Run(name, func(t *testing.T) {
			files := bundle(t, append([]string{"--target", "docker", "--size", "small"}, c.args...), "compose.yaml", ".env")
			expectServer(t, shipped.Compose(t, files[0], "codeq", shipped.DotEnv(files[1])), map[string]any{"identityAudience": c.want})

			var values struct {
				Config struct {
					IdentityAudience string `yaml:"identityAudience"`
				} `yaml:"config"`
			}
			if err := yaml.Unmarshal([]byte(bundle(t, append([]string{"--target", "kubernetes"}, c.args...), "values.yaml")[0]), &values); err != nil || values.Config.IdentityAudience != c.want {
				t.Errorf("identityAudience = %q, %v; want %q", values.Config.IdentityAudience, err, c.want)
			}
		})
	}
}
