package shipped

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestComposeSubstitutesAsDockerComposeDoes(t *testing.T) {
	const file = `
services:
  mapping:
    environment:
      PLAIN: "8080"
      SET: ${SET}
      UNSET: ${UNSET}
      DEFAULT: ${UNSET:-fallback}
      EMPTY_DEFAULT: ${UNSET:-}
      SET_DEFAULT: ${SET:-fallback}
      REQUIRED: ${SET:?set it}
      TWO: "${SET}-${UNSET:-b}"
  list:
    environment:
      - JSON=${UNSET:-{"token":"t","raw":{"role":"ADMIN"}}}
      - PLAIN=a=b
`
	vars := map[string]string{"SET": "value"}
	want := map[string]string{
		"PLAIN": "8080", "SET": "value", "UNSET": "", "DEFAULT": "fallback", "EMPTY_DEFAULT": "",
		"SET_DEFAULT": "value", "REQUIRED": "value", "TWO": "value-b",
	}
	if got := Compose(t, file, "mapping", vars); !maps.Equal(got, want) {
		t.Errorf("mapping = %v, want %v", got, want)
	}
	want = map[string]string{"JSON": `{"token":"t","raw":{"role":"ADMIN"}}`, "PLAIN": "a=b"}
	if got := StopGracePeriod(t, file+"    stop_grace_period: 1m30s\n", "list"); got != 90*time.Second {
		t.Errorf("list has %s to stop, want 90s", got)
	}
	if got := StopGracePeriod(t, file, "mapping"); got != 10*time.Second {
		t.Errorf("mapping has %s to stop, want what Docker gives it", got)
	}
	if got := Compose(t, file, "list", vars); !maps.Equal(got, want) {
		t.Errorf("list = %v, want %v", got, want)
	}
}

func TestPublishedPorts(t *testing.T) {
	const file = `
services:
  codeq:
    ports:
      - "${CODEQ_PORT:-8080}:8080"
      - "19091:9091"
  worker: {}
`
	for name, c := range map[string]struct {
		service string
		vars    map[string]string
		want    map[string]string
	}{
		"with the defaults": {"codeq", nil, map[string]string{"8080": "8080", "9091": "19091"}},
		"with a variable":   {"codeq", map[string]string{"CODEQ_PORT": "80"}, map[string]string{"8080": "80", "9091": "19091"}},
		"without ports":     {"worker", nil, map[string]string{}},
	} {
		if got := Published(t, file, c.service, c.vars); !maps.Equal(got, c.want) {
			t.Errorf("%s: the published ports are %v, want %v", name, got, c.want)
		}
	}
}

func TestDotEnv(t *testing.T) {
	got := DotEnv("# comment\nA=1\n\n#B=2\nC={\"x\":\"y=z\"}\nD=\n")
	if want := map[string]string{"A": "1", "C": `{"x":"y=z"}`, "D": ""}; !maps.Equal(got, want) {
		t.Errorf("DotEnv = %v, want %v", got, want)
	}
}

func TestBlocksOfOneSection(t *testing.T) {
	const document = "# Title\n" +
		"```bash\nbefore\n```\n" +
		"## Steps\n" +
		"```bash\n# not a heading\nfirst\n  indented\n```\n" +
		"```yaml\n# neither\nsecond: 2\n```\n" +
		"1. In a list:\n\n" +
		"   ```bash\n   third\n     indented\n   ```\n" +
		"### After\n" +
		"```bash\nafter\n```\n"
	for language, want := range map[string][]string{
		"bash": {"# not a heading\nfirst\n  indented\n", "third\n  indented\n"},
		"yaml": {"# neither\nsecond: 2\n"},
	} {
		if got := blocks(document, "## Steps", language); !slices.Equal(got, want) {
			t.Errorf("blocks of %s = %q, want %q", language, got, want)
		}
	}
}

func TestBlocksComeFromTheRepository(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "document.md")
	if err := os.WriteFile(outside, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := read(outside); err == nil {
		t.Error("read returns a file that is not in the repository")
	}
	if got := Blocks(t, Path("helm", "codeq", "README.md"), "## Install", "bash"); !strings.Contains(got[0], "helm install") {
		t.Errorf("the first block is %q, want the command that installs the chart", got[0])
	}
}

func TestPodsReadTheirOwnFileAndTheSecrets(t *testing.T) {
	const manifests = `
apiVersion: v1
kind: Secret
metadata: {name: codeq-secrets}
data: {WEBHOOK_HMAC_SECRET: czNjcjN0, LOG_LEVEL: ZGVidWc=}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: codeq-config}
data:
  codeq-0.yaml: |
    port: 9000
  codeq-1.yaml: |
    port: 9001
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: codeq}
spec:
  replicas: 2
  template:
    spec:
      containers:
        - name: codeq
          envFrom:
            - {secretRef: {name: codeq-secrets}}
          env:
            - name: POD_NAME
              valueFrom: {fieldRef: {fieldPath: metadata.name}}
            - {name: CODEQ_CONFIG_PATH, value: /etc/codeq/$(POD_NAME).yaml}
            - {name: LOG_LEVEL, value: warn}
          volumeMounts:
            - {name: config, mountPath: /etc/codeq}
            - {name: data, mountPath: /var/lib/codeq}
      volumes:
        - {name: config, configMap: {name: codeq-config}}
        - {name: data, emptyDir: {}}
`
	pods := Pods(t, manifests)
	if len(pods) != 2 {
		t.Fatalf("Pods = %v, want two", pods)
	}
	for name, want := range map[string]string{"codeq-0": "port: 9000", "codeq-1": "port: 9001"} {
		got := pods[name]
		file, err := os.ReadFile(got["CODEQ_CONFIG_PATH"])
		if err != nil || strings.TrimSpace(string(file)) != want {
			t.Errorf("%s: CODEQ_CONFIG_PATH = %q, which holds %q, %v; want %q", name, got["CODEQ_CONFIG_PATH"], file, err, want)
		}
		if got["POD_NAME"] != name || got["WEBHOOK_HMAC_SECRET"] != "s3cr3t" || got["LOG_LEVEL"] != "warn" || len(got) != 4 {
			t.Errorf("%s: environment = %v", name, got)
		}
	}
}

func TestPathIsInTheRepository(t *testing.T) {
	if _, err := os.Stat(Path("go.mod")); err != nil {
		t.Error(err)
	}
}
