//go:build helm

package charttest

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/releases"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
)

var flagPrevious = flag.String("chart.previous", "", "release to upgrade from, such as v0.8.0 (default: the newest one before HEAD)")

// A cluster that somebody has installed from what the last release has published, its
// chart and its image, moves to this chart and this server with the command of the
// README. Producers and workers go on meanwhile, and no acknowledged task is lost.
func TestUpgradeFromTheLastRelease(t *testing.T) {
	release := lastReleaseWithACluster(t)
	version := strings.TrimPrefix(release, "v")
	n := newNamespace(t, "codeq") // the README names it
	chart, _, _ := strings.Cut(published, " ")
	if _, err := n.try("helm", "show", "chart", chart, "--version", version); err != nil {
		t.Fatalf("the registry does not give out the chart of %s. A release publishes its chart after its tag, so while it is still running, repeat this afterwards.\n%v", release, err)
	}

	// Whoever installed it had the README of that release.
	readme, err := output(nil, "git", "-C", shipped.Path(), "show", release+":helm/codeq/README.md")
	if err != nil {
		t.Fatal(err)
	}
	install := shipped.BlocksOf(t, "the README of "+release, strings.ReplaceAll(readme, "x.y.z", version), "## Install", "bash")
	if len(install) != 2 {
		t.Fatalf("the README of %s has %d blocks of commands, want the install and the values of a cluster", release, len(install))
	}
	n.follow(install[1])
	n.edit("my-values.yaml", clusterValues)
	// A volume for the files of results, which codeq install gave every cluster.
	n.edit("my-values.yaml", "persistence: {artifacts: {enabled: true}}")
	n.follow(install[0])
	n.expectReady(nodes)
	for _, server := range eachNode(n, nodes) {
		server.expectVersion(t, version)
	}

	api := n.expose(30080)
	finished := api.createSome(t, "finished", 20)
	complete(t, finished, api)
	// Nobody works on this queue before the upgrade is over.
	waiting := api.queue("LATER").createSome(t, "waiting", 20)

	// Kubernetes would let no upgrade take a volume away from the nodes.
	n.refused("Set persistence.artifacts.enabled=true", "upgrade", "codeq", shipped.Path("helm", "codeq"),
		"--namespace", "codeq", "--values", "my-values.yaml", "--set", "persistence.artifacts.enabled=false")

	loads := []*load{api.startLoad("upgrade"), api.connectingAgain().startLoad("upgrade-reconnecting")}
	workers := []*worker{api.startWorker(), api.connectingAgain().startWorker()}
	n.edit("my-values.yaml", imageValues(currentServer)) // nobody has published the server of this tree
	n.sayThatPlaintextIsMeant("my-values.yaml")
	n.readme(readmeBlocks(t, "## Upgrades")[0])
	n.run("kubectl", "rollout", "status", "statefulset/codeq", "--timeout", readyTimeout.String())
	var acknowledged []string
	for _, load := range loads {
		acknowledged = append(acknowledged, load.finish(t)...)
		load.expectNoneTwice(t)
	}

	servers := eachNode(n, nodes)
	for _, server := range servers {
		server.expectVersion(t, currentServer)
	}
	expectOneLeaderPerShard(t, servers)
	api.expectAll(t, append(finished, acknowledged...), "COMPLETED")
	for _, worker := range workers {
		worker.finish(t)
	}
	api.expectAll(t, waiting, "PENDING")
	complete(t, waiting, servers[0].queue("LATER"))
	for _, server := range servers {
		server.expectAll(t, waiting, "COMPLETED")
	}
}

// sayThatPlaintextIsMeant does what the operator of a cluster without TLS does before
// an upgrade to v0.9.0 or later: the values of v0.8.0 did not say how the port between
// the nodes is protected. With those the chart refuses the upgrade, and replaces no pod,
// because the first one would not start again. Values that say it already stay as they
// are.
func (n *namespace) sayThatPlaintextIsMeant(values string) {
	n.t.Helper()
	content, err := os.ReadFile(filepath.Join(n.dir, values))
	if err != nil {
		n.t.Fatal(err)
	}
	if strings.Contains(string(content), "allowInsecure") {
		return
	}
	n.refused("say that plaintext is meant: config.raft.allowInsecure: true", "upgrade", "codeq", shipped.Path("helm", "codeq"), "--values", values)
	n.expectReady(nodes)
	n.edit(values, plaintextValues)
}

// lastReleaseWithACluster returns the tag of the last release, which is the one that make
// test-upgrade begins with too. It skips the test while the chart of that one is from
// before v0.8.0.
func lastReleaseWithACluster(t *testing.T) string {
	t.Helper()
	if *flagPrevious != "" {
		return *flagPrevious
	}
	release, err := releases.Before(shipped.Path())
	if err != nil {
		t.Fatal(err)
	}
	var major, minor int
	if _, err := fmt.Sscanf(release, "v%d.%d.", &major, &minor); err != nil {
		t.Fatalf("the tag of the last release is %q: %v", release, err)
	}
	if major == 0 && minor < 8 {
		t.Skipf("the last release is %s. The first one whose chart installs a cluster is v0.8.0, so there is no cluster to upgrade yet", release)
	}
	return release
}
