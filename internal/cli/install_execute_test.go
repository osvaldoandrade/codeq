package cli

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// install runs codeq install --execute with the words of line. A script of the shell
// stands for docker and for helm.
func install(t *testing.T, script, line string) ended {
	t.Helper()
	tools := t.TempDir()
	for _, tool := range []string{"docker", "helm"} {
		if err := os.WriteFile(filepath.Join(tools, tool), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools)
	return shell{}.codeq(t, "install --execute --no-prompt --output-dir "+t.TempDir()+" "+line)
}

// asked runs a command with the token of its profile, and returns the address and the token
// of its requests. Nobody answers them.
func asked(t *testing.T, line string) string {
	t.Helper()
	var requests []string
	shell{own: true, node: roundTrip(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.URL.Host+" "+r.Header.Get("Authorization"))
		return nil, errNoServer
	})}.codeq(t, line)
	return strings.Join(slices.Compact(requests), ", ")
}

// After codeq install --execute on the machine of a developer the other commands work: they
// go to the server that runs there, with the token that it takes.
func TestTheCommandsUseTheInstalledServer(t *testing.T) {
	const devServer = "localhost:8080 Bearer dev-token"
	withoutSettings(t)
	if done := install(t, "exit 0", "--target docker"); done.status != 0 {
		t.Fatalf("codeq install: %+v", done)
	}
	if got := asked(t, "queue stats render_video"); got != devServer {
		t.Errorf("after an installation codeq asks %q, want %q", got, devServer)
	}
	cfg, _, err := loadConfig()
	if p := cfg.Profiles["default"]; err != nil || p.BaseURL != "http://localhost:8080" || p.ProducerToken != "dev-token" || p.WorkerToken != "dev-token" {
		t.Errorf("after an installation the profile is %+v (%v)", p, err)
	}

	// The profile of another server is not lost, and the output says what makes one for this
	// server.
	for before, p := range map[string]profile{
		"codeq.example.com Bearer producer-token": {BaseURL: "https://codeq.example.com"},
		"localhost:8080 Bearer of-a-producer":     {BaseURL: "http://localhost:8080", ProducerToken: "of-a-producer"},
		"localhost:8080 Bearer of-a-worker":       {WorkerToken: "of-a-worker"},
		"localhost:8080 Bearer of-both":           {Token: "of-both"},
	} {
		withoutSettings(t)
		if err := saveConfig(cliConfig{CurrentProfile: "work", Profiles: map[string]profile{"work": p}}, configPath()); err != nil {
			t.Fatal(err)
		}
		done := install(t, "exit 0", "--target docker")
		if got := asked(t, "auth whoami --worker"); got != before {
			t.Errorf("codeq asks %q, want %q as before the installation", got, before)
		}
		_, advice, _ := strings.Cut(done.stdout, "is for another server and stays as it is. For a profile of this one run:\n  codeq ")
		if done = (shell{}).codeq(t, advice); done.status != 0 {
			t.Errorf("codeq %s: %+v", advice, done)
		}
		if got := asked(t, "queue stats render_video"); got != devServer {
			t.Errorf("after codeq %s the commands ask %q, want %q", advice, got, devServer)
		}
	}

	// An installation with a profile of its own has the commands use that.
	withoutSettings(t)
	if err := saveConfig(cliConfig{CurrentProfile: "work", Profiles: map[string]profile{"work": {ProducerToken: "tok"}}}, configPath()); err != nil {
		t.Fatal(err)
	}
	if done := install(t, "exit 0", "--target docker --profile local"); done.status != 0 {
		t.Fatalf("codeq install: %+v", done)
	}
	if got := asked(t, "queue stats render_video"); got != devServer {
		t.Errorf("after an installation with --profile codeq asks %q, want %q", got, devServer)
	}
}

// The questions of codeq install propose what an empty answer means, and they are asked
// again after an answer that is none.
func TestTheQuestionsOfTheInstaller(t *testing.T) {
	for name, tc := range map[string]struct {
		answers string
		want    installOptions
		says    string
	}{
		"empty answers": {
			"\n\n\n\n\n\n\n",
			installOptions{Target: "docker", Size: "dev", OutputDir: "codeq-install", Image: publishedImage},
			"Size (dev/small/medium/large) [dev]: ",
		},
		"an image of its own": {
			"docker\ndev\n\nyes\n\nsecret\nn\n",
			installOptions{Target: "docker", Size: "dev", OutputDir: "codeq-install", Build: true, Image: localImage, WebhookHmacSecret: "secret"},
			"Server image [" + localImage + "]: ",
		},
		"production in Kubernetes": {
			"nomad\nk8s\nhuge\nmedium\nout\njobs\napps\nchart\n\njobs.acme.io\nhttps://id.acme.io\n\nhttps://id.acme.io/jwks\nhttps://id.acme.io\n\n\nmaybe\ny\n",
			installOptions{
				Target: "kubernetes", Size: "medium", OutputDir: "out", Release: "jobs", Namespace: "apps", Chart: "chart", Domain: "jobs.acme.io",
				IdentityServiceURL: "https://id.acme.io", IdentityAudience: defaultIdentityAudience, WorkerJwksURL: "https://id.acme.io/jwks",
				WorkerIssuer: "https://id.acme.io", WorkerAudience: "codeq-worker", Execute: true,
			},
			"Choose one of: docker, kubernetes, k8s, helm\nTarget (docker/kubernetes) [docker]: " +
				"Size (dev/small/medium/large) [small]: Choose one of: dev, small, medium, large\n",
		},
	} {
		var screen bytes.Buffer
		var got installOptions
		err := runInstallWizard(&dialog{in: bufio.NewReader(strings.NewReader(tc.answers)), out: &screen}, &got)
		if err != nil || got != tc.want {
			t.Errorf("%s: the answers say %+v (%v), want %+v", name, got, err, tc.want)
		}
		if !strings.Contains(screen.String(), tc.says) {
			t.Errorf("%s: the questions are\n%s\nwant\n%s", name, screen.String(), tc.says)
		}
	}
}

// Without a server that takes the token of a developer there is nothing to keep.
func TestAnInstallationWithoutAProfile(t *testing.T) {
	for name, tc := range map[string]struct {
		script, line string
		want         ended
	}{
		"production": {"exit 0", "--target docker --size small --identity-service-url https://id.acme.io " +
			"--worker-jwks-url https://id.acme.io/jwks --worker-issuer https://id.acme.io", ended{}},
		"docker fails": {"echo no room >&2; exit 3", "--target docker", ended{status: 1, stderr: "no room\n[ERROR] docker has failed: exit status 3\n"}},
	} {
		withoutSettings(t)
		got := install(t, tc.script, tc.line)
		if got.stdout = ""; got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
		if _, err := os.Stat(configPath()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: there is a profile now (%v)", name, err)
		}
	}
}

// The command that makes a server in Kubernetes reachable names the service of the chart.
func TestTheWayToAServerInKubernetes(t *testing.T) {
	for _, release := range []string{"codeq", "jobs"} {
		services := map[string]int{} // the port for HTTP of each
		manifests := yaml.NewDecoder(strings.NewReader(renderRelease(t, release, "--set", signedTokens)))
		for {
			var object struct {
				Kind     string                `yaml:"kind"`
				Metadata struct{ Name string } `yaml:"metadata"`
				Spec     struct {
					ClusterIP string `yaml:"clusterIP"`
					Ports     []struct {
						Name string
						Port int
					}
				} `yaml:"spec"`
			}
			if err := manifests.Decode(&object); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			for _, port := range object.Spec.Ports {
				if object.Kind == "Service" && object.Spec.ClusterIP != "None" && port.Name == "http" {
					services[object.Metadata.Name] = port.Port
				}
			}
		}
		if len(services) != 1 {
			t.Fatalf("the chart has the services %v for clients", services)
		}
		name := slices.Collect(maps.Keys(services))[0]
		want := "kubectl port-forward --namespace apps service/" + name + " 8080:" + strconv.Itoa(services[name]) + "\n"

		t.Run(release, func(t *testing.T) {
			withoutSettings(t)
			done := install(t, "exit 0", "--target kubernetes --size dev --namespace apps --release "+release+" --chart "+shipped.Path("helm", "codeq"))
			if done.status != 0 || !strings.Contains(done.stdout, want) {
				t.Errorf("codeq install ended with %d and printed\n%s%swant\n%s", done.status, done.stdout, done.stderr, want)
			}
			if got := asked(t, "queue stats render_video"); got != "localhost:8080 Bearer dev-token" {
				t.Errorf("after it codeq asks %q", got)
			}
		})
	}
}
