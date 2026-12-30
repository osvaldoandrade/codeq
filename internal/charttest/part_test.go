//go:build helm

package charttest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// otherPart is an application next to codeQ in one release. Its pods wait for a
// machine that does not exist, so they need no image.
const otherPart = `
{{- $labels := dict "app.kubernetes.io/name" "other" "app.kubernetes.io/instance" .Release.Name "app.kubernetes.io/managed-by" .Release.Service | toJson }}
{{- range list "Deployment" "StatefulSet" }}
apiVersion: apps/v1
kind: {{ . }}
metadata: {name: other, labels: {{ $labels }}}
spec:
  selector: {matchLabels: {{ $labels }}}
  template:
    metadata: {labels: {{ $labels }}}
    spec:
      nodeSelector: {machine: none}
      containers: [{name: other, image: none}]
---
{{- end }}
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: other, labels: {{ $labels }}}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Mi}}
`

// platform makes a chart that has a chart of codeQ as a part.
func (n *namespace) platform(name, codeq string) {
	n.t.Helper()
	n.write(name+"/Chart.yaml", "{apiVersion: v2, name: platform, version: 1.0.0}")
	n.write(name+"/templates/other.yaml", otherPart)
	parts := filepath.Join(n.dir, name, "charts")
	if err := os.Mkdir(parts, 0o700); err != nil {
		n.t.Fatal(err)
	}
	if err := os.Symlink(codeq, filepath.Join(parts, "codeq")); err != nil {
		n.t.Fatal(err)
	}
}

// The chart can be a part of a larger one. The release then has pods, claims and
// a server that are none of codeQ's, and the checks before an upgrade must not
// take them for it: nobody could ever upgrade. The streams of the server are
// reached through its Service there as anywhere.
func TestAsAPartOfAnotherChart(t *testing.T) {
	n := newNamespace(t, "part")
	n.platform("platform", shipped.Path("helm", "codeq"))
	// The chart installs nothing until the values say who signs the tokens of
	// producers, and here these are fixed tokens.
	n.write("my-values.yaml", "codeq: {"+strings.TrimSpace(imageValues(currentServer))+fmt.Sprintf(
		", config: {producerAuthProvider: static, workerAuthProvider: static}, secrets: {producerAuthConfig: '%s', workerAuthConfig: '%s'}}",
		producerAuth, workerAuth))

	n.run("helm", "install", "codeq", "platform", "--values", "my-values.yaml")
	n.run("kubectl", "rollout", "status", "statefulset/codeq", "--timeout=3m")
	streamATask(t, n, newCodeQ(n.forward("service/codeq", 80)))

	upgrade := []string{"upgrade", "codeq", "platform", "--values", "my-values.yaml"}
	n.run("helm", upgrade...)
	n.refused("this release is a single node", append(upgrade, "--set", "codeq.replicaCount=3")...)
	n.refused("the objects of this release are called codeq", append(upgrade, "--set", "codeq.fullnameOverride=tasks")...)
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
	id, err := producer.Produce(ctx, producerclient.CreateRequest{Command: streamed, Payload: json.RawMessage(`{"n":1}`)})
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
	if err := <-ended; err != nil {
		t.Errorf("worker stream: %v", err)
	}
}
