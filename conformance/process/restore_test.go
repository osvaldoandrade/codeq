package process

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
)

const (
	operatorToken      = "operator-token"
	operatorAuthConfig = `{"token":"operator-token","subject":"operator","scopes":["codeq:operator"],"raw":{"tenantId":"acme"}}`
)

// inDirectory is basic over a data directory with a number of shards, for a
// producer who may also take a backup.
func inDirectory(t *testing.T, path string, shards int) *node.Settings {
	t.Helper()
	cfg := basic(t)
	cfg.ProducerAuthConfig = json.RawMessage(operatorAuthConfig)
	cfg.Persist("path", path)
	cfg.Persist("numShards", shards)
	return cfg
}

// askForBackup returns the answer to a request for a backup, before its body is read.
func askForBackup(t *testing.T, url string) (status int, body io.Reader) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/v1/codeq/admin/cluster/backup", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+operatorToken)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp.StatusCode, resp.Body
}

// takeBackup writes the backup of the server at url to a file and returns its path.
func takeBackup(t *testing.T, url string) string {
	t.Helper()
	status, body := askForBackup(t, url)
	raw, err := io.ReadAll(body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("the backup: status %d, %v, %.300q", status, err, raw)
	}
	path := filepath.Join(t.TempDir(), "codeq.tar")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// clusterOf returns the ID of the cluster that a server belongs to.
func clusterOf(t *testing.T, r *running) string {
	t.Helper()
	var version struct {
		ClusterID string `json:"clusterId"`
	}
	_, body := r.call(t, http.MethodGet, "/version", "", "")
	if err := json.Unmarshal([]byte(body), &version); err != nil || version.ClusterID == "" {
		t.Fatalf("no cluster in %s (%v)", body, err)
	}
	return version.ClusterID
}

// The client reads nothing after the first byte, and the state is more than the
// connection holds.
func TestAStopDoesNotWaitForABackup(t *testing.T) {
	t.Parallel()
	cfg := inDirectory(t, filepath.Join(t.TempDir(), "pebble"), 1)
	cfg.Shutdown.GracePeriodSeconds = 3600
	r := start(t, cfg)
	task := `{"command":"RENDER","payload":"` + strings.Repeat("x", 1_000_000) + `"}`
	for range 40 {
		if status, answer := r.call(t, http.MethodPost, "/v1/codeq/tasks", operatorToken, task); status != http.StatusAccepted {
			t.Fatalf("create a task: %d %.300s", status, answer)
		}
	}
	status, backup := askForBackup(t, r.URL())
	if _, err := io.ReadFull(backup, make([]byte, 1)); err != nil || status != http.StatusOK {
		t.Fatalf("the backup begins with %d and %v", status, err)
	}
	r.Stop()
	if n, err := io.Copy(io.Discard, backup); err == nil {
		t.Fatalf("the client read %d bytes more and saw the end", n)
	}
}

// What an operator does after the loss of a node: the backup, the command, and a
// server with the directory it wrote.
func TestARestoredDirectoryIsServed(t *testing.T) {
	t.Parallel()
	const shards = 3
	old := start(t, inDirectory(t, filepath.Join(t.TempDir(), "old"), shards))
	created := make([]string, 20)
	for i := range created {
		created[i] = old.createTask(t, operatorToken)
	}
	from, oldID := takeBackup(t, old.URL()), clusterOf(t, old)
	lost := old.createTask(t, operatorToken)

	into := filepath.Join(t.TempDir(), "volume", "pebble")
	stdout, stderr, status := run(t, nil, "restore", "--from", from, "--data-dir", into)
	if status != 0 || stderr != "" {
		t.Fatalf("exit status %d, errors:\n%s", status, stderr)
	}
	restored := start(t, inDirectory(t, into, shards))
	newID := clusterOf(t, restored)
	if newID == oldID {
		t.Errorf("the restored node is in the cluster of the backup, %s", oldID)
	}
	for _, line := range []string{
		"checking " + from, "writing shard 3 of 3", "restored the backup of ", "into " + into,
		newID + ", a new one; the backup is of cluster " + oldID, "shards            3, and persistenceConfig.numShards has to say the same",
	} {
		if !strings.Contains(stdout, line) {
			t.Errorf("the output lacks %q:\n%s", line, stdout)
		}
	}
	for _, id := range created {
		if status, body := restored.call(t, http.MethodGet, "/v1/codeq/tasks/"+id, operatorToken, ""); status != http.StatusOK {
			t.Errorf("task %s, which was created before the backup: %d %s", id, status, body)
		}
	}
	if status, _ := restored.call(t, http.MethodGet, "/v1/codeq/tasks/"+lost, operatorToken, ""); status != http.StatusNotFound {
		t.Errorf("the task that was created after the backup: %d, want 404", status)
	}
	restored.Stop()

	// The number of shards is the one of the backup.
	if said := refused(t, inDirectory(t, into, 1)); !strings.Contains(said, "numShards") {
		t.Errorf("another number of shards: %s", said)
	}
	// The directory is in use now, and a restore leaves it alone.
	refuse(t, "is not empty", "--from", from, "--data-dir", into)
	start(t, inDirectory(t, into, shards))
}

// refuse runs a restore that fails with one line that says why.
func refuse(t *testing.T, why string, args ...string) {
	t.Helper()
	stdout, stderr, status := run(t, nil, append([]string{"restore"}, args...)...)
	// How the system writes its errors, with a capital or without one, is up to the language.
	if status != 1 || !strings.HasPrefix(stderr, "[ERROR] ") || !strings.Contains(strings.ToLower(stderr), strings.ToLower(why)) ||
		strings.Count(stderr, "\n") != 1 || strings.Contains(stdout, "restored") {
		t.Errorf("exit status %d, output:\n%serrors:\n%swant 1 and %q", status, stdout, stderr, why)
	}
}

func TestARestoreOfWhatIsNoBackupIsRefused(t *testing.T) {
	t.Parallel()
	into := filepath.Join(t.TempDir(), "pebble")
	from := writeFile(t, strings.Repeat("port: 8080\n", 1000))
	refuse(t, from+": this is not a backup of codeQ", "--from", from, "--data-dir", into)
	refuse(t, "no such file", "--from", from+".tar", "--data-dir", into)
	if _, err := os.Stat(into); !os.IsNotExist(err) {
		t.Errorf("a refused restore made the directory (stat: %v)", err)
	}
}

// namesIn lists what is in a directory, without what is further down.
func namesIn(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	return names
}

// A restore that is killed leaves a directory that no server starts with. The
// same command brings it to its end.
func TestAKilledRestoreIsRunAgain(t *testing.T) {
	t.Parallel()
	const shards = 8 // each one is a store of its own, so there is a lot left to do after the second
	old := start(t, inDirectory(t, filepath.Join(t.TempDir(), "old"), shards))
	id := old.createTask(t, operatorToken)
	from, into := takeBackup(t, old.URL()), t.TempDir()

	restore := node.Command(t, nil, "restore", "--from", from, "--data-dir", into)
	stdout, err := restore.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := restore.Start(); err != nil {
		t.Fatal(err)
	}
	release := node.Guard(t, restore)
	lines := bufio.NewScanner(stdout)
	for lines.Scan() && !strings.HasPrefix(lines.Text(), "writing shard 2 of") {
		continue
	}
	if err := restore.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, stdout)
	err = restore.Wait()
	release()
	if err == nil {
		t.Fatal("the restore came to its end before it was killed")
	}

	if said := refused(t, inDirectory(t, into, shards)); !strings.Contains(said, "data directory "+into+" holds a part of a backup only") {
		t.Fatalf("a server that starts with the directory says %s", said)
	}
	if stdout, stderr, status := run(t, nil, "restore", "--from", from, "--data-dir", into); status != 0 || stderr != "" {
		t.Fatalf("the same command again: exit status %d, output:\n%serrors:\n%s", status, stdout, stderr)
	}
	undisturbed := filepath.Join(t.TempDir(), "undisturbed")
	if _, stderr, status := run(t, nil, "restore", "--from", from, "--data-dir", undisturbed); status != 0 {
		t.Fatalf("a restore that nobody kills: exit status %d, errors:\n%s", status, stderr)
	}
	if got, want := namesIn(t, into), namesIn(t, undisturbed); !slices.Equal(got, want) {
		t.Errorf("the restore that was killed once leaves %q, and one that was not %q", got, want)
	}
	restored := start(t, inDirectory(t, into, shards))
	if status, body := restored.call(t, http.MethodGet, "/v1/codeq/tasks/"+id, operatorToken, ""); status != http.StatusOK {
		t.Errorf("the task of the backup: %d %s", status, body)
	}
}
