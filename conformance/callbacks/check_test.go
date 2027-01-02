package callbacks

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

// checkable is a configuration that CheckConfig accepts, on a data directory
// that does not exist.
func checkable(t *testing.T) *node.Settings {
	t.Helper()
	persistence, err := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "pebble")})
	if err != nil {
		t.Fatal(err)
	}
	return &node.Settings{
		Env: "dev", WorkerAudience: "codeq-worker", PersistenceConfig: persistence,
		ProducerAuthProvider: "static", ProducerAuthConfig: json.RawMessage(`{"token":"p"}`),
		WorkerAuthProvider: "static", WorkerAuthConfig: json.RawMessage(`{"token":"w"}`),
	}
}
