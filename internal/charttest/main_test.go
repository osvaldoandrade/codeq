//go:build helm

package charttest

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

var (
	flagName = flag.String("kind.name", "codeq-chart", "name of the kind cluster that the tests make, and the first part of the names of their images")
	flagKeep = flag.Bool("kind.keep", false, "leave the cluster and the images when the tests are done")
)

// commandTimeout ends a command that hangs. The longest ones build an image.
const commandTimeout = 10 * time.Minute

// The tags of the server images. The next one is the current server under
// another name, which is all an upgrade needs to replace every pod.
const (
	currentServer = "current"
	nextServer    = "next"
	oldServer     = "old"
)

// kindConfig makes a node of its own for the cluster, with ports that Docker
// connects to free ports of this machine: one for the Service of each test that
// needs an address while pods are replaced.
const kindConfig = `kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: 30080, listenAddress: 127.0.0.1, hostPort: 0}
      - {containerPort: 30081, listenAddress: 127.0.0.1, hostPort: 0}
      - {containerPort: 30082, listenAddress: 127.0.0.1, hostPort: 0}
`

// shared is what TestMain prepares for the tests.
var shared struct {
	dir string
	// kubeconfig leads to the cluster of the tests and to no other.
	kubeconfig string
	// oldRelease is the tag of the last release whose chart installed a
	// Deployment, and oldChart that chart.
	oldRelease string
	oldChart   string
}

func TestMain(m *testing.M) {
	flag.Parse()
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "codeq-chart-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	shared.dir, shared.kubeconfig = dir, filepath.Join(dir, "kubeconfig")

	if !*flagKeep {
		defer removeImages()
	}
	if !done("build the images", buildImages) || !done("make the cluster", makeCluster) {
		return 1
	}
	// From here on the cluster is the one of the tests: to make it fails when there
	// is one of that name already.
	if !*flagKeep {
		defer removeCluster()
	}
	if !done("load the images", loadImages) {
		return 1
	}
	return m.Run()
}

// done takes a step of the preparation and reports whether it succeeded.
func done(what string, step func() error) bool {
	started := time.Now()
	if err := step(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", what, err)
		return false
	}
	fmt.Printf("%s: %s\n", what, time.Since(started).Round(time.Second))
	return true
}

func image(tag string) string { return *flagName + "/codeq-service:" + tag }

// buildImages builds the server of this tree, and the one of the old release
// from its tag.
func buildImages() error {
	root := shipped.Path()
	if _, err := output(nil, "docker", "build", "--quiet", "--build-arg", "VERSION="+currentServer, "--tag", image(currentServer), root); err != nil {
		return err
	}
	if _, err := output(nil, "docker", "tag", image(currentServer), image(nextServer)); err != nil {
		return err
	}
	var err error
	if shared.oldRelease, err = lastReleaseWithADeployment(root); err != nil {
		return err
	}
	source := filepath.Join(shared.dir, "old")
	if err := os.Mkdir(source, 0o755); err != nil {
		return err
	}
	archive := source + ".tar"
	if _, err := output(nil, "git", "-C", root, "archive", "--output", archive, shared.oldRelease); err != nil {
		return err
	}
	if _, err := output(nil, "tar", "-x", "-f", archive, "-C", source); err != nil {
		return err
	}
	shared.oldChart = filepath.Join(source, "helm", "codeq")
	_, err = output(nil, "docker", "build", "--quiet", "--build-arg", "VERSION="+strings.TrimPrefix(shared.oldRelease, "v"), "--tag", image(oldServer), source)
	return err
}

// lastReleaseWithADeployment returns the tag of the newest release this tree
// descends from whose chart installed a Deployment.
func lastReleaseWithADeployment(root string) (string, error) {
	tags, err := output(nil, "git", "-C", root, "tag", "--list", "v*", "--merged", "HEAD", "--sort=-version:refname")
	if err != nil {
		return "", err
	}
	for _, tag := range strings.Fields(tags) {
		if strings.Contains(tag, "-") {
			continue // a release candidate
		}
		if _, err := output(nil, "git", "-C", root, "cat-file", "-e", tag+":helm/codeq/templates/deployment.yaml"); err == nil {
			return tag, nil
		}
	}
	return "", errors.New("no release tag has helm/codeq/templates/deployment.yaml; fetch the tags with git fetch --tags")
}

func makeCluster() error {
	_, err := output(func(kind *exec.Cmd) { kind.Stdin = strings.NewReader(kindConfig) },
		"kind", "create", "cluster", "--name", *flagName, "--kubeconfig", shared.kubeconfig, "--config", "-", "--wait", "3m")
	return err
}

func loadImages() error {
	_, err := output(nil, "kind", "load", "docker-image", "--name", *flagName, image(currentServer), image(nextServer), image(oldServer))
	return err
}

func removeCluster() {
	if _, err := output(nil, "kind", "delete", "cluster", "--name", *flagName, "--kubeconfig", shared.kubeconfig); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

// removeImages says nothing about an image that is not there: a build that
// failed made none.
func removeImages() {
	for _, tag := range []string{currentServer, nextServer, oldServer} {
		_, _ = output(nil, "docker", "image", "rm", image(tag))
	}
}

// output runs a command and returns what it wrote to its standard output. The
// error has the rest. prepare can change the command before it starts.
func output(prepare func(*exec.Cmd), name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.WaitDelay = time.Second // for what bash started, which keeps the output open
	if prepare != nil {
		prepare(command)
	}
	var stderr strings.Builder
	command.Stderr = &stderr
	out, err := command.Output()
	if err != nil {
		err = fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(string(out)), err
}
