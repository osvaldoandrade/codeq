//go:build helm

package charttest

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// nodes and shards are the size of the cluster under test.
const (
	nodes  = 3
	shards = 2
)

// clusterValues is what an operator changes in values-raft.yaml: here fixed
// tokens in place of an identity provider, and the image that kind holds.
var clusterValues = fmt.Sprintf(`
service: {type: NodePort}
config:
  persistenceConfig: {numShards: %d}
  producerAuthProvider: static
  workerAuthProvider: static
secrets:
  producerAuthConfig: %s
  workerAuthConfig: %s
`, shards, operatorAuth, workerAuth)

// plaintextValues say that the nodes are meant to replicate in plaintext, as
// values-raft.yaml does: only the pods of the test reach the port in the cluster
// of kind. The chart installs no cluster in plaintext whose values do not have it.
const plaintextValues = "config: {raft: {allowInsecure: true}}\n"

// clusterCommand returns the arguments of helm for a release with values-raft.yaml
// and my-values.yaml.
func clusterCommand(command string, args ...string) []string {
	return append([]string{
		command, "codeq", shipped.Path("helm", "codeq"),
		"--values", shipped.Path("helm", "codeq", "values-raft.yaml"), "--values", "my-values.yaml", "--timeout", "5m",
	}, args...)
}

// The cluster of values-raft.yaml forms, serves through the Service for clients,
// and loses nothing when its nodes are replaced, when one of them loses its
// volume, and when the cluster grows and shrinks.
func TestCluster(t *testing.T) {
	// The README of the chart has its commands for this name and this namespace.
	n := newNamespace(t, "codeq")
	n.installCLI()
	// The first install fails, because its image does not exist, and an upgrade with
	// the right one goes on from there.
	n.write("my-values.yaml", clusterValues+imageValues("none"))
	if _, err := n.try("helm", clusterCommand("install", "--wait", "--timeout", "5s")...); err == nil {
		t.Fatal("helm says that nodes without an image are ready")
	}
	n.refused("none of the 3 nodes of this cluster is ready", clusterCommand("upgrade", "--set", "replicaCount=5")...)
	n.write("my-values.yaml", clusterValues+imageValues(currentServer))
	n.run("helm", clusterCommand("upgrade")...)
	n.readme(readmeBlocks(t, "## Forming the cluster")[0])
	n.run("kubectl", "rollout", "status", "statefulset/codeq", "--timeout", readyTimeout.String())
	n.expectReady(nodes)
	servers := eachNode(n, nodes)
	expectOneLeaderPerShard(t, servers)

	api := n.expose(30080)
	first := api.createSome(t, "first", 20)
	complete(t, first, servers[0])
	api.expectAll(t, first, "COMPLETED")

	// Every pod is replaced while two producers go on. One of them keeps its
	// connection, which ends with the node.
	loads := []*load{api.startLoad("upgrade"), api.connectingAgain().startLoad("upgrade-reconnecting")}
	n.write("my-values.yaml", clusterValues+imageValues(nextServer))
	n.run("helm", clusterCommand("upgrade", "--wait")...)
	var acknowledged []string
	for _, load := range loads {
		acknowledged = append(acknowledged, load.finish(t)...)
		load.expectNoneTwice(t)
	}
	images := n.run("kubectl", "get", "pods", "--output", "jsonpath={.items[*].spec.containers[*].image}")
	if want := strings.TrimSpace(strings.Repeat(image(nextServer)+" ", nodes)); images != want {
		t.Fatalf("the pods run %s after the upgrade, want %s", images, want)
	}
	servers = eachNode(n, nodes)
	expectOneLeaderPerShard(t, servers)
	complete(t, acknowledged, servers[0])
	api.expectAll(t, acknowledged, "COMPLETED")

	n.refused("this release is a cluster and replicaCount is now 1", clusterCommand("upgrade", "--set", "replicaCount=1")...)
	n.refused("the objects of this release are called codeq", clusterCommand("upgrade", "--set", "fullnameOverride=tasks")...)

	load := api.startLoad("members")
	replaceANode(t, n, append(first, acknowledged...))
	addNodes(t, n, append(first, acknowledged...))
	servers = removeNodes(t, n)
	acknowledged = load.finish(t)
	complete(t, acknowledged, servers[0])
	api.expectAll(t, append(first, acknowledged...), "COMPLETED")
}

// readmeBlocks returns the commands in a section of the README of the chart.
func readmeBlocks(t *testing.T, heading string) []string {
	t.Helper()
	return shipped.Blocks(t, shipped.Path("helm", "codeq", "README.md"), heading, "bash")
}

// replaceANode takes the volume of a node away. The node is not a member again
// before an operator says so, and then it gets every task from the others.
func replaceANode(t *testing.T, n *namespace, finished []string) {
	t.Helper()
	n.restarted("codeq-2", func() { n.readme(readmeBlocks(t, "### A lost volume")[0]) })
	expectMembers(t, n, nodes)[2].expectAll(t, finished, "COMPLETED")
}

const moreNodes = 5

// addNodes makes a cluster of five. The new nodes have no setting that the others do
// not have, and wait all the same until somebody runs the commands that Helm prints. One
// of them starts again before that.
func addNodes(t *testing.T, n *namespace, finished []string) {
	t.Helper()
	said := n.run("helm", clusterCommand("upgrade", "--set", fmt.Sprintf("replicaCount=%d", moreNodes))...)
	commands := regexp.MustCompile(`codeq cluster add .*`).FindAllString(said, -1)
	add := strings.Join(commands, "\n") + "\n"
	if want := readmeBlocks(t, "## Scaling a cluster")[0]; add != want {
		t.Fatalf("helm says\n%sand the README of the chart\n%s", add, want)
	}
	theyWait := func() {
		for i, command := range commands {
			n.waitForLog(podName(nodes+i), command)
		}
		expectMembers(t, n, nodes)
	}
	theyWait()
	n.run("kubectl", "delete", "pod", podName(moreNodes-1))
	theyWait()

	n.readme(add)
	n.run("kubectl", "rollout", "status", "statefulset/codeq", "--timeout", readyTimeout.String())
	expectMembers(t, n, moreNodes)[moreNodes-1].expectAll(t, finished, "COMPLETED")
}

// removeNodes makes it a cluster of three again and returns a client of each node.
func removeNodes(t *testing.T, n *namespace) []*codeq {
	t.Helper()
	n.readme(readmeBlocks(t, "## Scaling a cluster")[1])
	n.run("helm", clusterCommand("upgrade", "--wait")...)
	for i := nodes; i < moreNodes; i++ {
		n.run("kubectl", "wait", "pod/"+podName(i), "--for=delete", "--timeout", readyTimeout.String())
	}
	return expectMembers(t, n, nodes)
}

// expectMembers requires that all pods are ready, and that they and nobody else
// vote in every shard. It returns a client of each node.
func expectMembers(t *testing.T, n *namespace, count int) []*codeq {
	t.Helper()
	n.expectReady(count)
	servers := eachNode(n, count)
	expectOneLeaderPerShard(t, servers)
	var want []string
	for i := range count {
		want = append(want, fmt.Sprintf("codeq-%d voter", i))
	}
	var overview membership.Overview
	if err := json.Unmarshal([]byte(n.run("bash", "-c", "codeq cluster members --json")), &overview); err != nil {
		t.Fatal(err)
	}
	if len(overview.Groups) != shards {
		t.Fatalf("the cluster has %d shards, want %d", len(overview.Groups), shards)
	}
	for _, group := range overview.Groups {
		var members []string
		for _, member := range group.Members {
			members = append(members, fmt.Sprintf("%s %s", member.ID, member.Suffrage))
		}
		slices.Sort(members)
		if !slices.Equal(members, want) {
			t.Errorf("the members of shard %d are %q, want %q", group.Number, members, want)
		}
	}
	return servers
}

func podName(i int) string { return fmt.Sprintf("codeq-%d", i) }

// eachNode returns a client of every node of the release codeq, a cluster with count
// nodes.
func eachNode(n *namespace, count int) []*codeq {
	n.t.Helper()
	return eachNodeOf(n, "codeq", count)
}

func eachNodeOf(n *namespace, release string, count int) []*codeq {
	n.t.Helper()
	servers := make([]*codeq, count)
	for i := range servers {
		pod := fmt.Sprintf("%s-%d", release, i)
		servers[i] = newCodeQ(n.forward("pod/"+pod, 8080))
		servers[i].pod = pod
	}
	return servers
}

// expectOneLeaderPerShard asks every node, since each one could have an answer
// of its own.
func expectOneLeaderPerShard(t *testing.T, servers []*codeq) {
	t.Helper()
	var leading map[int]string
	var problem error
	if !wait.Poll(readyTimeout, func() bool { leading, problem = oneLeaderPerShard(servers); return problem == nil }) {
		t.Fatal(problem)
	}
	t.Logf("the leaders of the shards are %v", leading)
}

func oneLeaderPerShard(servers []*codeq) (map[int]string, error) {
	leading := map[int]string{}
	for _, server := range servers {
		_, own, err := server.leaders()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", server.pod, err)
		}
		for _, shard := range own {
			if other, taken := leading[shard]; taken {
				return nil, fmt.Errorf("%s and %s both lead shard %d", other, server.pod, shard)
			}
			leading[shard] = server.pod
		}
	}
	if len(leading) != shards {
		return nil, fmt.Errorf("the shards with a leader are %v, want all %d", leading, shards)
	}
	for _, server := range servers {
		known, _, err := server.leaders()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", server.pod, err)
		}
		if !maps.Equal(known, leading) {
			return nil, fmt.Errorf("%s says the leaders are %v, they are %v", server.pod, known, leading)
		}
	}
	return leading, nil
}

// imageValues names an image of the tests, which only kind has.
func imageValues(tag string) string {
	repository, _, _ := strings.Cut(image(tag), ":")
	return fmt.Sprintf("image: {repository: %s, tag: %s, pullPolicy: Never}\n", repository, tag)
}
