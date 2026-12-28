//go:build helm

package charttest

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

// A new cluster with the values of the README: the nodes find each other with
// TLS alone, the kubelet and the nodes call HTTPS, and a client that knows the
// CA can use any node.
func TestClusterWithTLS(t *testing.T) {
	n := newNamespace(t, "tls")
	n.writeNodeCertificate()
	api := pki.NewCA(t, "api")
	pki.Write(t, n.dir, api.Issue(t, "codeq", pki.For(x509.ExtKeyUsageServerAuth), pki.Hosts("codeq.tls.svc", "*.codeq-headless.tls.svc")), api)
	n.run("kubectl", "create", "secret", "generic", "codeq-tls", "--from-file=tls.crt", "--from-file=tls.key", "--from-file=ca.crt")
	n.write("tls.yaml", shipped.Blocks(t, shipped.Path("helm", "codeq", "README.md"), "### TLS", "yaml")[0])
	n.write("my-values.yaml", clusterValues+imageValues(currentServer))
	n.run("helm", clusterCommand("install", "--wait", "--values", "tls.yaml")...)

	servers := eachNode(n, nodes)
	for _, server := range servers {
		server.url = strings.Replace(server.url, "http://", "https://", 1)
		server.http.Transport = &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: api.Pool(), ServerName: "codeq.tls.svc"}}
	}
	expectOneLeaderPerShard(t, servers)
	for i, server := range servers {
		// A node passes a task on to the one that leads its shard, and a claim too.
		tasks := server.createSome(t, podName(i), 5)
		complete(t, tasks, server)
		server.expectAll(t, tasks, "COMPLETED")
	}
	expectOnlyTLS(t, servers)

	// Without tls.yaml the nodes would go back to plaintext.
	n.refused("tls.raft would go from strict to off", clusterCommand("upgrade")...)
}

// A cluster that was installed without TLS gets there in the three upgrades of
// the README, while a producer goes on, and cannot take them all at once.
func TestClusterMovesToTLS(t *testing.T) {
	n := newNamespace(t, "tls-move")
	n.writeNodeCertificate()
	n.write("my-values.yaml", clusterValues+imageValues(currentServer))
	n.run("helm", clusterCommand("install", "--wait")...)
	upgrade := func(raft string) []string {
		return clusterCommand("upgrade", "--wait", "--set", "tls.raft.secretName=codeq-raft-tls,tls.raft."+raft)
	}
	n.refused("tls.raft would go from off to strict", upgrade("mode=strict")...)

	api := n.expose(30082)
	load := api.startLoad("move")
	for _, step := range []string{"mode=permissive", "mode=permissive,tls.raft.dialTLS=true", "mode=strict"} {
		n.run("helm", upgrade(step)...)
	}
	acknowledged := load.finish(t)
	load.expectNoneTwice(t)
	servers := eachNode(n, nodes)
	complete(t, acknowledged, servers[0])
	api.expectAll(t, acknowledged, "COMPLETED")
	expectOnlyTLS(t, servers)
}

// writeNodeCertificate makes the Secret codeq-raft-tls with the command of the
// README. Its certificate has none of the names of the nodes, which do not
// matter.
func (n *namespace) writeNodeCertificate() {
	n.t.Helper()
	ca := pki.NewCA(n.t, "nodes")
	pki.Write(n.t, n.dir, ca.Issue(n.t, "node", pki.Hosts("any.example.com")), ca)
	n.readme(shipped.Blocks(n.t, shipped.Path("helm", "codeq", "README.md"), "### TLS", "bash")[0])
}

// expectOnlyTLS requires that every node has used TLS with the others since it
// started, and nothing else.
func expectOnlyTLS(t *testing.T, servers []*codeq) {
	t.Helper()
	for i, server := range servers {
		if connections := server.raftConnections(t); connections["tls"] == 0 || connections["plaintext"] != 0 {
			t.Errorf("%s has the Raft connections %v, want TLS and no plaintext", podName(i), connections)
		}
	}
}

// raftConnections returns how many connections with other nodes a server has
// had since it started, by what they used: tls or plaintext.
func (c *codeq) raftConnections(t *testing.T) map[string]float64 {
	t.Helper()
	response, err := c.http.Get(c.url + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	metrics, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	connections := make(map[string]float64)
	for line := range strings.Lines(string(metrics)) {
		var direction, outcome string
		var count float64
		if _, err := fmt.Sscanf(line, "codeq_raft_connections_total{direction=%q,outcome=%q} %g", &direction, &outcome, &count); err == nil {
			connections[outcome] += count
		}
	}
	return connections
}
