//go:build helm

package charttest

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// operatorAuth is a producer that may also take a backup and add nodes.
const operatorAuth = `{"token":"producer","subject":"producer","scopes":["codeq:operator"],"raw":{"role":"ADMIN","tenantId":"acme"}}`

// A single node becomes a cluster with the commands of the README of the chart and
// the pod of docs/recovery.md, which is also the way back after the loss of every node.
// Nobody tells the nodes which of them has the backup.
func TestASingleNodeBecomesACluster(t *testing.T) {
	n := newNamespace(t, "codeq") // the documents name it
	n.installCLI()
	values := fmt.Sprintf(`
config:
  persistenceConfig: {numShards: %d}
  producerAuthProvider: static
  workerAuthProvider: static
secrets:
  producerAuthConfig: %s
  workerAuthConfig: %s
`, shards, operatorAuth, workerAuth) + imageValues(currentServer)
	n.write("my-values.yaml", values)
	n.write("my-cluster.yaml", fmt.Sprintf("replicaCount: %d\n", nodes)+values)
	n.edit("my-cluster.yaml", plaintextValues)

	n.run("helm", "install", "codeq", shipped.Path("helm", "codeq"), "--values", "my-values.yaml", "--wait", "--timeout", "5m")
	single := newCodeQ(n.forward("service/codeq", 80))
	finished := single.createSome(t, "finished", 10)
	complete(t, finished, single)
	waiting := single.createSome(t, "waiting", 20)
	n.refused("this release is a single node", "upgrade", "codeq", shipped.Path("helm", "codeq"), "--values", "my-cluster.yaml")

	steps := shipped.Blocks(t, shipped.Path("helm", "codeq", "README.md"), "## From a single node to a cluster", "bash")
	if len(steps) != 4 {
		t.Fatalf("the README has %d steps with commands, want the backup, the install, a look at the members and the nodes", len(steps))
	}
	n.withCLI(steps[0], single)
	n.restoreFor("codeq-cluster")

	// All pods start at the same time, and the first one may need long before it
	// answers. Here it gets its volume only after the others have asked for it: until
	// then the pod that has restored it is there again.
	n.run("kubectl", "apply", "--filename", "codeq-restore.yaml")
	n.run("kubectl", "wait", "pod/codeq-restore", "--for=condition=PodScheduled", "--timeout", readyTimeout.String())
	install, ready, _ := strings.Cut(steps[1], "\n")
	n.readme(install)
	for i := 1; i < nodes; i++ {
		n.waitForLog(fmt.Sprintf("codeq-cluster-%d", i), "still without an answer: codeq-cluster-0")
	}
	n.run("kubectl", "delete", "pod", "codeq-restore", "--now")
	n.readme(ready)

	members := n.withCLI(steps[2], newCodeQ(n.forward("service/codeq-cluster", 80)))
	if named := slices.Compact(regexp.MustCompile(`codeq-cluster-\d`).FindAllString(members, -1)); !slices.Equal(named, []string{"codeq-cluster-0"}) {
		t.Fatalf("the restored cluster has the members %v, want the first node alone:\n%s", named, members)
	}
	n.readme(steps[3])

	servers := eachNodeOf(n, "codeq-cluster", nodes)
	expectOneLeaderPerShard(t, servers)
	for _, server := range servers {
		server.expectAll(t, finished, "COMPLETED")
		server.expectAll(t, waiting, "PENDING")
	}
	complete(t, waiting, servers[0])

	// The chart goes on with the claim that it did not make, and the volume of the
	// single node is still there.
	n.run("helm", "upgrade", "codeq-cluster", shipped.Path("helm", "codeq"), "--values", "my-cluster.yaml")
	n.run("kubectl", "get", "persistentvolumeclaim", "codeq-pebble")
}

// installCLI puts the command codeq of this tree where the commands of a document
// find it.
func (n *namespace) installCLI() {
	n.t.Helper()
	bin := n.t.TempDir()
	n.run("go", "build", "-C", shipped.Path(), "-o", filepath.Join(bin, "codeq"), "./cmd/codeq")
	for i, variable := range n.env {
		if path, found := strings.CutPrefix(variable, "PATH="); found {
			n.env[i] = "PATH=" + bin + string(filepath.ListSeparator) + path
		}
	}
}

// withCLI runs commands of the README that use the command codeq, and returns what they
// say. A document forwards a port of its own choice, which may be taken here, so server
// stands in for it, also for the commands after these.
func (n *namespace) withCLI(commands string, server *codeq) string {
	n.t.Helper()
	forward, rest, _ := strings.Cut(commands, "\n")
	export, rest, _ := strings.Cut(rest, "\n")
	if !strings.HasPrefix(forward, "kubectl port-forward service/") || !strings.HasPrefix(export, "export CODEQ_BASE_URL=http://localhost:") {
		n.t.Fatalf("the commands do not begin with the forward of a port and the address of the server:\n%s", commands)
	}
	n.talkTo(server)
	return n.readme(rest)
}

// restoreFor writes codeq.tar into the claim of the first node of a release, with the
// pod and the commands of docs/recovery.md.
func (n *namespace) restoreFor(release string) {
	n.t.Helper()
	const section = "## In Kubernetes"
	guide := shipped.Path("docs", "recovery.md")
	pod := shipped.Blocks(n.t, guide, section, "yaml")[0]
	for old, now := range map[string]string{
		"pebble-codeq-0":                             "pebble-" + release + "-0",
		"app.kubernetes.io/instance: codeq":          "app.kubernetes.io/instance: " + release,
		"ghcr.io/osvaldoandrade/codeq-service:x.y.z": image(currentServer) + "\n      imagePullPolicy: Never",
		"[ReadWriteOnce]":                            "[ReadWriteOncePod]", // so that a pod can keep it from another
	} {
		if !strings.Contains(pod, old) {
			n.t.Fatalf("the pod of %s does not have %s:\n%s", guide, old, pod)
		}
		pod = strings.ReplaceAll(pod, old, now)
	}
	n.write("codeq-restore.yaml", pod)
	n.readme(shipped.Blocks(n.t, guide, section, "bash")[1])
}
