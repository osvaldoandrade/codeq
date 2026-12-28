//go:build unix

package server

import (
	"bufio"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// A restore that is killed leaves a directory that no server starts with. The
// same command brings it to its end.
func TestAKilledRestoreIsRunAgain(t *testing.T) {
	const shards = 8 // each one is a store of its own, so there is a lot left to do after the second
	old := start(t, WithConfig(inDirectory(t, filepath.Join(t.TempDir(), "old"), shards)))
	id := old.createTask(t, operatorToken)
	from, into := takeBackup(t, old.url), t.TempDir()

	restore := binary(t, nil, restoreName, "--from", from, "--data-dir", into)
	stdout, err := restore.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := restore.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	for lines.Scan() && !strings.HasPrefix(lines.Text(), "writing shard 2 of") {
		continue
	}
	if err := restore.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, stdout)
	if err := restore.Wait(); err == nil {
		t.Fatal("the restore came to its end before it was killed")
	}

	if _, err := tryStart(t, WithConfig(inDirectory(t, into, shards))); err == nil || !strings.Contains(err.Error(), "holds a part of a backup only") {
		t.Fatalf("a server that starts with the directory: %v", err)
	}
	if stdout, stderr, status := run(t, nil, restoreName, "--from", from, "--data-dir", into); status != 0 || stderr != "" {
		t.Fatalf("the same command again: exit status %d, output:\n%serrors:\n%s", status, stdout, stderr)
	}
	left, err := filepath.Glob(filepath.Join(into, "codeq-restore*"))
	if err != nil || len(left) != 0 {
		t.Errorf("the restore left %v (%v)", left, err)
	}
	restored := start(t, WithConfig(inDirectory(t, into, shards)))
	if status, body := restored.call(t, http.MethodGet, "/v1/codeq/tasks/"+id, operatorToken, ""); status != http.StatusOK {
		t.Errorf("the task of the backup: %d %s", status, body)
	}
}
