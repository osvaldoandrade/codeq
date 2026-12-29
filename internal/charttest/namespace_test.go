//go:build helm

package charttest

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// readyTimeout bounds how long pods may take to be ready, and to be gone.
const readyTimeout = 3 * time.Minute

// published is how the README of the chart names the chart of a release.
const published = "oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z"

// A namespace is where one test works: a namespace of the cluster, and a
// directory with the files that its commands name. It is the current namespace of
// kubectl and helm there, so that the commands of a document run as they are.
type namespace struct {
	t   *testing.T
	dir string
	env []string
}

func newNamespace(t *testing.T, name string) *namespace {
	t.Helper()
	n := &namespace{t: t, dir: t.TempDir()}
	config, err := os.ReadFile(shared.kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	n.write("kubeconfig", string(config))
	// Helm, kubectl and codeq have variables that lead to another cluster.
	n.env = slices.DeleteFunc(os.Environ(), func(variable string) bool {
		return strings.HasPrefix(variable, "HELM_") || strings.HasPrefix(variable, "KUBE") || strings.HasPrefix(variable, "CODEQ_")
	})
	n.env = append(n.env, "KUBECONFIG="+filepath.Join(n.dir, "kubeconfig"), "CODEQ_CONFIG_DIR="+n.dir)
	// The documents name the namespace codeq, so more than one test works there, and
	// what the one before had goes while the tests run on, or now with -kind.keep.
	n.run("kubectl", "delete", "namespace", name, "--ignore-not-found", "--timeout", readyTimeout.String())
	n.run("kubectl", "create", "namespace", name)
	n.run("kubectl", "config", "set-context", "--current", "--namespace", name)
	t.Cleanup(func() {
		if t.Failed() {
			n.report()
		}
		if !*flagKeep {
			n.run("kubectl", "delete", "namespace", name, "--wait=false")
		}
	})
	return n
}

// write makes a file in the directory of the namespace, or below it.
func (n *namespace) write(name, content string) {
	n.t.Helper()
	path := filepath.Join(n.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		n.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		n.t.Fatal(err)
	}
}

// edit changes some of the values in a file, as somebody does with an editor.
func (n *namespace) edit(name, changes string) {
	n.t.Helper()
	content, err := os.ReadFile(filepath.Join(n.dir, name))
	if err != nil {
		n.t.Fatal(err)
	}
	values, changed := map[string]any{}, map[string]any{}
	if err := errors.Join(yaml.Unmarshal(content, &values), yaml.Unmarshal([]byte(changes), &changed)); err != nil {
		n.t.Fatalf("%s: %v", name, err)
	}
	merge(values, changed)
	if content, err = yaml.Marshal(values); err != nil {
		n.t.Fatal(err)
	}
	n.write(name, string(content))
}

// merge puts some values into others, as Helm does with a second file.
func merge(values, changed map[string]any) {
	for name, value := range changed {
		into, isBlock := values[name].(map[string]any)
		if from, both := value.(map[string]any); both && isBlock {
			merge(into, from)
			continue
		}
		values[name] = value
	}
}

func (n *namespace) try(name string, args ...string) (string, error) {
	return output(func(command *exec.Cmd) { command.Dir, command.Env = n.dir, n.env }, name, args...)
}

// run runs a command, which has to succeed, and returns its output.
func (n *namespace) run(name string, args ...string) string {
	n.t.Helper()
	out, err := n.try(name, args...)
	if err != nil {
		n.t.Fatal(err)
	}
	return out
}

// refused runs a helm command that the chart has to refuse, for the reason
// given, without a new revision of the release. It returns what Helm said.
func (n *namespace) refused(reason string, args ...string) string {
	n.t.Helper()
	before := n.run("helm", "history", "codeq")
	_, err := n.try("helm", args...)
	if err == nil {
		n.t.Fatalf("helm %v: the chart accepts it, want it to say: %s", args, reason)
	}
	if !strings.Contains(err.Error(), reason) {
		n.t.Fatalf("%v\nwant it to say: %s", err, reason)
	}
	if after := n.run("helm", "history", "codeq"); after != before {
		n.t.Fatalf("helm %v was refused and changed the release:\n%s", args, after)
	}
	return err.Error()
}

// readme runs commands from the README of the chart, with the chart of this tree
// in place of a published one, and returns what they say.
func (n *namespace) readme(commands string) string {
	n.t.Helper()
	return n.follow(strings.ReplaceAll(commands, published, shipped.Path("helm", "codeq")))
}

// follow runs commands of a document as they are, and returns what they say.
func (n *namespace) follow(commands string) string {
	n.t.Helper()
	n.t.Logf("as the README says:\n%s", commands)
	return n.run("bash", "-euo", "pipefail", "-c", commands)
}

// talkTo makes server the one that the command codeq talks to from now on.
func (n *namespace) talkTo(server *codeq) {
	n.env = append(n.env, "CODEQ_BASE_URL="+server.url, "CODEQ_PRODUCER_TOKEN="+producerToken)
}

// expose makes the Service for clients reachable from this machine, for the
// command codeq too, and returns a client of it. The chart has no value for a node
// port, so the test sets it.
func (n *namespace) expose(nodePort int) *codeq {
	n.t.Helper()
	n.run("kubectl", "patch", "service", "codeq", "--patch", fmt.Sprintf(`{"spec":{"ports":[{"port":80,"nodePort":%d}]}}`, nodePort))
	api := newCodeQ(n.run("docker", "port", *flagName+"-control-plane", strconv.Itoa(nodePort)+"/tcp"))
	// Kubernetes opens the port a moment later.
	wait.Until(n.t, readyTimeout, "the Service to answer", func() bool { return api.call(http.MethodGet, "/livez", "", nil, nil) == nil })
	n.talkTo(api)
	return api
}

// forward connects a port of a pod or of a Service with a free one of this
// machine until the test ends, and returns its address.
func (n *namespace) forward(target string, port int) string {
	n.t.Helper()
	command := exec.CommandContext(n.t.Context(), "kubectl", "port-forward", target, ":"+strconv.Itoa(port))
	command.Env = n.env
	out, err := command.StdoutPipe()
	if err != nil {
		n.t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(func() { _ = command.Wait() })
	line, err := bufio.NewReader(out).ReadString('\n')
	address := regexp.MustCompile(`127\.0\.0\.1:\d+`).FindString(line)
	if address == "" {
		n.t.Fatalf("kubectl port-forward %s: %q, %v", target, line, err)
	}
	return address
}

// restarted returns once a pod has been replaced and the new one is ready.
func (n *namespace) restarted(pod string, replace func()) {
	n.t.Helper()
	const state = `jsonpath={.metadata.uid} {.status.conditions[?(@.type=="Ready")].status}`
	before, _, _ := strings.Cut(n.run("kubectl", "get", "pod", pod, "--output", state), " ")
	replace()
	wait.Until(n.t, readyTimeout, "a new "+pod+" to be ready", func() bool {
		now, err := n.try("kubectl", "get", "pod", pod, "--output", state)
		uid, ready, _ := strings.Cut(now, " ")
		return err == nil && uid != before && ready == "True"
	})
}

// expectReady requires that so many pods are ready, and no more.
func (n *namespace) expectReady(count int) {
	n.t.Helper()
	if ready := n.run("kubectl", "get", "statefulset", "codeq", "--output", "jsonpath={.status.readyReplicas}"); ready != strconv.Itoa(count) {
		n.t.Fatalf("%q nodes are ready, want %d", ready, count)
	}
}

// waitForLog waits until the log of a pod has a text.
func (n *namespace) waitForLog(pod, text string) {
	n.t.Helper()
	wait.Until(n.t, readyTimeout, "the log of "+pod+" to say "+text, func() bool {
		log, err := n.try("kubectl", "logs", pod)
		return err == nil && strings.Contains(log, text)
	})
}

// report prints what there is to know about a test that failed.
func (n *namespace) report() {
	for _, about := range [][]string{
		{"helm", "history", "codeq"},
		{"kubectl", "get", "deployments,statefulsets,pods,services,persistentvolumeclaims", "--output", "wide"},
		{"kubectl", "get", "events", "--sort-by", ".lastTimestamp"},
		{"kubectl", "logs", "--selector", "app.kubernetes.io/name=codeq", "--prefix", "--tail", "40"},
	} {
		out, err := n.try(about[0], about[1:]...)
		n.t.Logf("%s\n%s\n%v", strings.Join(about, " "), out, err)
	}
}
