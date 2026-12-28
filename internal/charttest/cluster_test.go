//go:build helm

package charttest

import (
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"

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
`, shards, producerAuth, workerAuth)

// clusterCommand returns the arguments of helm for a release with values-raft.yaml
// and my-values.yaml.
func clusterCommand(command string, args ...string) []string {
	return append([]string{
		command, "codeq", shipped.Path("helm", "codeq"),
		"--values", shipped.Path("helm", "codeq", "values-raft.yaml"), "--values", "my-values.yaml", "--timeout", "5m",
	}, args...)
}

// The cluster of values-raft.yaml forms, serves through the Service for clients,
// and loses nothing when its nodes are replaced or one of them loses its volume.
func TestCluster(t *testing.T) {
	n := newNamespace(t, "cluster")
	readme := shipped.Path("helm", "codeq", "README.md")
	// The first install fails, because its image does not exist, and an upgrade with
	// the right one goes on from there.
	n.write("my-values.yaml", clusterValues+imageValues("none"))
	if _, err := n.try("helm", clusterCommand("install", "--wait", "--timeout", "5s")...); err == nil {
		t.Fatal("helm says that nodes without an image are ready")
	}
	n.write("my-values.yaml", clusterValues+imageValues(currentServer))
	n.run("helm", clusterCommand("upgrade")...)
	n.readme(shipped.Blocks(t, readme, "## Forming the cluster", "bash")[0])
	n.run("kubectl", "rollout", "status", "statefulset/codeq", "--timeout", readyTimeout.String())
	if ready := n.run("kubectl", "get", "statefulset", "codeq", "--output", "jsonpath={.status.readyReplicas}"); ready != strconv.Itoa(nodes) {
		t.Fatalf("%s nodes are ready after the install, want %d", ready, nodes)
	}
	servers := eachNode(n)
	expectOneLeaderPerShard(t, servers)

	api := n.expose(30080)
	first := api.createSome(t, "first", 20)
	complete(t, first, servers[0])
	api.expectAll(t, first, "COMPLETED")

	// Every pod is replaced while a producer goes on.
	load := api.startLoad("upgrade")
	n.run("helm", clusterCommand("upgrade", "--wait", "--set", "image.tag="+nextServer)...)
	acknowledged := load.finish(t)
	images := n.run("kubectl", "get", "pods", "--output", "jsonpath={.items[*].spec.containers[*].image}")
	if want := strings.TrimSpace(strings.Repeat(image(nextServer)+" ", nodes)); images != want {
		t.Fatalf("the pods run %s after the upgrade, want %s", images, want)
	}
	servers = eachNode(n)
	expectOneLeaderPerShard(t, servers)
	complete(t, acknowledged, servers[0])
	api.expectAll(t, acknowledged, "COMPLETED")

	// The cluster exists, so no node may form a new one any more.
	files := n.run("kubectl", "get", "configmap", "codeq-config", "--output", "jsonpath={.data}")
	if off, on := strings.Count(files, "bootstrap: false"), strings.Count(files, "bootstrap: true"); off != nodes || on != 0 {
		t.Errorf("after an upgrade %d nodes may form a cluster and %d may not, want none and %d", on, off, nodes)
	}

	// A node without its volume gets every task from the others.
	replace := shipped.Blocks(t, readme, "## Volumes", "bash")[1]
	n.restarted("codeq-2", func() { n.readme(replace) })
	servers = eachNode(n)
	servers[2].expectAll(t, append(first, acknowledged...), "COMPLETED")
	expectOneLeaderPerShard(t, servers)

	n.refused("this release is a cluster and replicaCount is now 1", clusterCommand("upgrade", "--set", "replicaCount=1")...)
	n.refused("the objects of this release are called codeq", clusterCommand("upgrade", "--set", "fullnameOverride=tasks")...)
}

func podName(i int) string { return fmt.Sprintf("codeq-%d", i) }

// eachNode returns a client of every node of the release codeq.
func eachNode(n *namespace) []*codeq {
	n.t.Helper()
	return eachNodeOf(n, "codeq")
}

func eachNodeOf(n *namespace, release string) []*codeq {
	n.t.Helper()
	servers := make([]*codeq, nodes)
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
