package shipped

import (
	"maps"
	"os"
	"strings"
	"testing"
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
	if got := Compose(t, file, "list", vars); !maps.Equal(got, want) {
		t.Errorf("list = %v, want %v", got, want)
	}
}

func TestDotEnv(t *testing.T) {
	got := DotEnv("# comment\nA=1\n\n#B=2\nC={\"x\":\"y=z\"}\nD=\n")
	if want := map[string]string{"A": "1", "C": `{"x":"y=z"}`, "D": ""}; !maps.Equal(got, want) {
		t.Errorf("DotEnv = %v, want %v", got, want)
	}
}

func TestContainerReadsTheMountedFileAndTheSecrets(t *testing.T) {
	const rendered = `
apiVersion: v1
kind: Secret
metadata: {name: codeq-secrets}
data: {webhookHmacSecret: czNjcjN0}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: codeq-config}
data:
  codeq.yaml: |
    port: 9000
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: codeq}
spec:
  template:
    spec:
      containers:
        - name: codeq
          env:
            - {name: CODEQ_CONFIG_PATH, value: /etc/codeq/codeq.yaml}
            - {name: PORT, value: "9001"}
            - name: WEBHOOK_HMAC_SECRET
              valueFrom: {secretKeyRef: {name: codeq-secrets, key: webhookHmacSecret}}
          volumeMounts:
            - {name: config, mountPath: /etc/codeq/codeq.yaml, subPath: codeq.yaml}
            - {name: data, mountPath: /var/lib/codeq}
      volumes:
        - {name: config, configMap: {name: codeq-config}}
        - {name: data, emptyDir: {}}
`
	got := Container(t, rendered)
	file, err := os.ReadFile(got["CODEQ_CONFIG_PATH"])
	if err != nil || strings.TrimSpace(string(file)) != "port: 9000" {
		t.Errorf("CODEQ_CONFIG_PATH = %q, which holds %q, %v; want the content of the ConfigMap", got["CODEQ_CONFIG_PATH"], file, err)
	}
	if got["PORT"] != "9001" || got["WEBHOOK_HMAC_SECRET"] != "s3cr3t" || len(got) != 3 {
		t.Errorf("environment = %v", got)
	}
}

func TestPathIsInTheRepository(t *testing.T) {
	if _, err := os.Stat(Path("go.mod")); err != nil {
		t.Error(err)
	}
}
