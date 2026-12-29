//go:build helm

package charttest

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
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
// take them for it: nobody could ever upgrade.
func TestAsAPartOfAnotherChart(t *testing.T) {
	n := newNamespace(t, "part")
	n.platform("old-platform", shared.oldChart)
	n.platform("platform", shipped.Path("helm", "codeq"))
	values := func(server, more string) string {
		return "codeq: {" + strings.TrimSpace(imageValues(server)) + more + "}"
	}
	n.write("old-values.yaml", values(oldServer, ""))
	// The old chart had an identity service built in. This one installs nothing until the
	// values say who signs the tokens of producers, and here these are fixed tokens.
	n.write("my-values.yaml", values(currentServer, fmt.Sprintf(
		", config: {producerAuthProvider: static, workerAuthProvider: static}, secrets: {producerAuthConfig: '%s', workerAuthConfig: '%s'}",
		producerAuth, workerAuth)))

	n.run("helm", "install", "codeq", "old-platform", "--values", "old-values.yaml")
	upgrade := []string{"upgrade", "codeq", "platform", "--values", "my-values.yaml"}
	stop := regexp.MustCompile(`kubectl scale .* --timeout=2m`).FindString(n.refused("the server of this release still runs", upgrade...))
	t.Logf("as the chart says:\n%s", stop)
	n.run("bash", "-euo", "pipefail", "-c", stop)
	n.run("helm", upgrade...)
	n.run("kubectl", "rollout", "status", "statefulset/codeq", "--timeout=3m")

	n.run("helm", upgrade...)
	n.refused("this release is a single node", append(upgrade, "--set", "codeq.replicaCount=3")...)
	n.refused("the objects of this release are called codeq", append(upgrade, "--set", "codeq.fullnameOverride=tasks")...)
}
