package cli

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
	// What codeQ installs has no setting that the operator should delete.
	cfg, err := config.LoadConfigOptional(os.Getenv("CODEQ_CONFIG_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	if old := cfg.Deprecations(); len(old) != 0 {
		t.Errorf("the bundle has deprecated settings: %+v", old)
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
			env := shipped.Compose(t, files[0], "codeq", shipped.DotEnv(files[1]))
			if env["CODEQ_ENV"] != want["env"] {
				t.Errorf("CODEQ_ENV = %q, want %q", env["CODEQ_ENV"], want["env"])
			}
			expectServer(t, env, want)
		})
	}
}

func TestEveryHelmBundleConfiguresTheServer(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("helm is needed to check the bundles: %v", err)
		}
		t.Skip("helm is not installed; the Kubernetes bundles are not checked")
	}
	for size, want := range installSizes {
		t.Run(size, func(t *testing.T) {
			values := filepath.Join(t.TempDir(), "values.yaml")
			if err := os.WriteFile(values, []byte(bundle(t, []string{"--target", "kubernetes", "--size", size}, "values.yaml")[0]), 0o600); err != nil {
				t.Fatal(err)
			}
			rendered, err := exec.CommandContext(t.Context(), helm, "template", "codeq", shipped.Path("helm", "codeq"), "-f", values).Output()
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				t.Fatalf("helm template: %v\n%s", err, exit.Stderr)
			}
			expectServer(t, shipped.Container(t, string(rendered)), want)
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
