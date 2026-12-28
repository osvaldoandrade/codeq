//go:build helm

package charttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// oldValues installs the chart that made a Deployment. It has no values for the
// tokens.
var oldValues = fmt.Sprintf(`
service: {type: NodePort}
extraEnv:
  - {name: PRODUCER_AUTH_PROVIDER, value: static}
  - {name: PRODUCER_AUTH_CONFIG, value: '%s'}
  - {name: WORKER_AUTH_PROVIDER, value: static}
  - {name: WORKER_AUTH_CONFIG, value: '%s'}
`, producerAuth, workerAuth)

// newValues is what the README of the chart makes of them. The variable keeps
// the way back open.
func newValues(clusterVersion int) string {
	return fmt.Sprintf(`
service: {type: NodePort}
config:
  producerAuthProvider: static
  workerAuthProvider: static
  producerStreamAddr: ":9092"
  workerStreamAddr: ":9091"
secrets:
  producerAuthConfig: %s
  workerAuthConfig: %s
extraEnv:
  - {name: RAFT_MAX_CLUSTER_VERSION, value: "%d"}
`, producerAuth, workerAuth, clusterVersion)
}

// A release of the chart that installed a Deployment moves to this one and back
// with the commands of the README, and its tasks are there every time.
func TestMoveFromTheChartWithADeployment(t *testing.T) {
	t.Logf("moving from the chart and the server of %s", shared.oldRelease)
	n := newNamespace(t, "move")
	n.write("old-values.yaml", oldValues+imageValues(oldServer))
	n.run("helm", "install", "codeq", shared.oldChart, "--values", "old-values.yaml", "--wait", "--timeout", "5m")
	api := n.expose(30081)
	finished := api.createSome(t, "finished", 10)
	complete(t, finished, api)
	waiting := api.createSome(t, "waiting", 20)

	n.write("my-values.yaml", newValues(clusterVersionOf(t, api))+imageValues(currentServer))
	upgrade := []string{"upgrade", "codeq", shipped.Path("helm", "codeq"), "--values", "my-values.yaml"}
	n.refused("the server of this release still runs", upgrade...)
	api.expectAll(t, waiting, "PENDING")

	steps := shipped.Blocks(t, shipped.Path("helm", "codeq", "README.md"), "### Moving from the chart of v0.7.0", "bash")
	if len(steps) != 4 {
		t.Fatalf("the README has %d steps with commands, want three there and one back", len(steps))
	}
	n.readme(steps[0])
	n.readme(steps[1])
	n.refused("the claim codeq-pebble has the tasks of this release", append(upgrade, "--set", "replicaCount=3")...)

	// An upgrade that fails halfway, here because Kubernetes refuses the Ingress,
	// leaves the StatefulSet next to the Deployment. The next one goes on.
	if _, err := n.try("helm", append(upgrade, "--set", "ingress.enabled=true",
		"--set-json", `ingress.hosts=[{"host":"no host","paths":[{"path":"/","pathType":"Prefix"}]}]`)...); err == nil {
		t.Fatal("Kubernetes accepts an Ingress for a host with a space in its name")
	}
	n.run("kubectl", "get", "deployment/codeq", "statefulset/codeq")
	wait.Until(t, readyTimeout, "the pod of the StatefulSet", func() bool {
		_, err := n.try("kubectl", "get", "pod", "codeq-0")
		return err == nil
	})
	n.readme(steps[2])
	api = n.expose(30081)
	api.expectAll(t, finished, "COMPLETED")
	api.expectAll(t, waiting, "PENDING")
	complete(t, waiting[:10], api)
	streamATask(t, n, api)

	n.readme(steps[3])
	api = n.expose(30081)
	api.expectAll(t, append(finished, waiting[:10]...), "COMPLETED")
	complete(t, waiting[10:], api)

	// An upgrade once more, and then a release that is gone and comes back.
	n.readme(steps[1])
	n.readme(steps[2])
	n.run("helm", "uninstall", "codeq", "--wait")
	n.run("helm", "install", "codeq", shipped.Path("helm", "codeq"), "--values", "my-values.yaml", "--wait", "--timeout", "5m")
	n.expose(30081).expectAll(t, append(finished, waiting...), "COMPLETED")
}

// clusterVersionOf returns the highest cluster version of a server. A release
// before v0.7.0 does not report one; it can apply version 1.
func clusterVersionOf(t *testing.T, server *codeq) int {
	t.Helper()
	var version struct {
		Max int `json:"maxClusterVersion"`
	}
	if err := server.call(http.MethodGet, "/version", "", nil, &version); err != nil {
		t.Fatal(err)
	}
	return max(version.Max, 1)
}

// streamATask passes a task from a producer to a worker over the two streams of
// the Service.
func streamATask(t *testing.T, n *namespace, api *codeq) {
	t.Helper()
	const streamed = "STREAMED"
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	producer, err := producerclient.New(producerclient.Config{Addr: n.forward("service/codeq", 9092), Token: producerToken})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = producer.Close() }()
	session, err := producer.Connect(ctx)
	if err != nil {
		t.Fatalf("producer stream: %v", err)
	}
	id, err := session.Produce(ctx, producerclient.CreateRequest{Command: streamed, Payload: json.RawMessage(`{"n":1}`)})
	if err != nil {
		t.Fatalf("producer stream: %v", err)
	}
	worker, err := workerclient.New(workerclient.Config{Addr: n.forward("service/codeq", 9091), Token: workerToken, Commands: []string{streamed}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.Close() }()
	ended := make(chan error, 1)
	go func() {
		ended <- worker.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
			return workerclient.Completed(map[string]any{"ok": true})
		})
	}()
	api.expectAll(t, []string{id}, "COMPLETED")
	cancel()
	if err := <-ended; err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("worker stream: %v", err)
	}
}
