//go:build unix

package server

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// killable is a server over a data directory that outlives its process.
type killable struct {
	*startedBinary
	dir  string
	file string
	env  map[string]string
}

// newKillable prepares n servers, which form a Raft cluster when there are
// several. settings go into the persistenceConfig of each.
func newKillable(t *testing.T, n int, settings string) []*killable {
	t.Helper()
	free, err := ports.Free(n)
	if err != nil {
		t.Fatal(err)
	}
	peers := make([]string, n)
	for i, port := range free {
		peers[i] = fmt.Sprintf("n%d=127.0.0.1:%d", i+1, port)
	}
	servers := make([]*killable, n)
	for i := range servers {
		dir := t.TempDir()
		servers[i] = &killable{dir: dir, file: fmt.Sprintf(`
localArtifactsDir: %s
persistenceConfig: {path: %q%s}
storage: {reserveBytes: 0, admissionMaxUsedFraction: 1}
producerAuthProvider: static
producerAuthConfig: %s
workerAuthProvider: static
workerAuthConfig: %s
`, t.TempDir(), dir, settings, producerAuthConfig, workerAuthConfig)}
		if n > 1 {
			id, address, _ := strings.Cut(peers[i], "=")
			servers[i].env = map[string]string{
				"RAFT_ENABLED": "true", "RAFT_BOOTSTRAP": strconv.FormatBool(i == 0),
				"RAFT_SELF_ID": id, "RAFT_BIND_ADDR": address, "RAFT_PEERS": strings.Join(peers, ","),
				"RAFT_HEARTBEAT_MS": "300", "RAFT_ELECTION_MS": "300", "RAFT_LEADER_LEASE_MS": "300",
			}
		}
	}
	return servers
}

func startAll(t *testing.T, servers ...*killable) {
	t.Helper()
	for _, s := range servers {
		s.startedBinary = startBinary(t, s.file, s.env)
	}
}

// stopAll ends the servers as an orchestrator does.
func stopAll(t *testing.T, servers ...*killable) {
	t.Helper()
	for _, s := range servers {
		if status := s.stop(); status != 0 {
			t.Fatalf("exit status %d after SIGTERM", status)
		}
	}
}

// kill9 kills every server before it waits for the first.
func kill9(t *testing.T, servers ...*killable) {
	t.Helper()
	for _, s := range servers {
		if err := s.process.Kill(); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range servers {
		<-s.ended
	}
}

// inFiles reports whether the files of the store hold the text, that is
// whether the write that carried it has left the memory of the process.
func (k *killable) inFiles(t *testing.T, text string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(k.dir, func(path string, _ fs.DirEntry, _ error) error {
		// A directory, and a file that Pebble removes meanwhile, hold nothing.
		data, _ := os.ReadFile(path)
		found = found || bytes.Contains(data, []byte(text))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// create has whichever server accepts it create the task.
func create(t *testing.T, id string, servers ...*killable) {
	t.Helper()
	body := fmt.Sprintf(`{"command":"RENDER","payload":{},"taskId":%q}`, id)
	wait.Until(t, runTimeout, "a server to accept "+id, func() bool {
		return slices.ContainsFunc(servers, func(s *killable) bool {
			status, _, err := tryCall(http.MethodPost, s.url+"/v1/codeq/tasks", producerToken, body)
			return err == nil && status == http.StatusAccepted
		})
	})
}

// task asks one server for the task and returns the status of the answer.
func (k *killable) task(id string) int {
	status, _, err := tryCall(http.MethodGet, k.url+"/v1/codeq/tasks/"+id, producerToken, "")
	if err != nil {
		return 0
	}
	return status
}

// awaitTasks waits until every server has every task.
func awaitTasks(t *testing.T, servers []*killable, ids ...string) {
	t.Helper()
	for _, s := range servers {
		for _, id := range ids {
			wait.Until(t, runTimeout, id+" on every server", func() bool { return s.task(id) == http.StatusOK })
		}
	}
}

// layouts are the ways to run codeQ that differ in the stores behind a task.
// None of them syncs its commits, which a cluster has to be told.
var layouts = []struct {
	name     string
	nodes    int
	settings string
}{
	{"one node", 1, ""},
	{"four shards", 1, ", numShards: 4"},
	{"three nodes", 3, ", fsyncOnCommit: false"},
}

// warned reports whether the server has logged a warning with the event.
func (k *killable) warned(t *testing.T, event string) bool {
	t.Helper()
	return slices.ContainsFunc(k.lines(t), func(line string) bool { return strings.Contains(line, event) })
}

// By default a cluster keeps what it acknowledges, whatever happens to its
// nodes. The kill comes right after the answer and hits all of them, and the
// sync that would follow the write is off.
func TestAClusterKeepsWhatItAcknowledges(t *testing.T) {
	servers := newKillable(t, 3, ", syncIntervalMs: 0")
	startAll(t, servers...)
	create(t, "acknowledged", servers...)
	kill9(t, servers...)
	startAll(t, servers...)
	awaitTasks(t, servers, "acknowledged")
	for i, s := range servers {
		if s.warned(t, "unsynced") {
			t.Errorf("server %d warns about writes that are not synced", i+1)
		}
	}
	stopAll(t, servers...)
}

// An acknowledged task survives a kill -9 although nothing is written after it
// (#837): it leaves the memory of the process by itself. Every server is
// killed at the same time, so that no copy in a peer can stand in.
func TestAnAcknowledgedTaskSurvivesAKill(t *testing.T) {
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			servers := newKillable(t, l.nodes, l.settings)
			startAll(t, servers...)
			// Four for each of four shards.
			ids := make([]string, 16)
			for i := range ids {
				ids[i] = fmt.Sprintf("acknowledged-%02d", i)
				create(t, ids[i], servers...)
			}
			for _, s := range servers {
				for _, id := range ids {
					wait.Until(t, runTimeout, id+" to leave the memory of the process", func() bool { return s.inFiles(t, id) })
				}
			}
			kill9(t, servers...)
			startAll(t, servers...)
			awaitTasks(t, servers, ids...)
			stopAll(t, servers...)
		})
	}
}

// Without the sync the same kill takes the task along, from every node of a
// cluster at once. So the test above can see a loss in every layout, and
// syncIntervalMs: 0 is what it is documented to be. A clean stop loses nothing.
func TestWithoutTheSyncAKillLosesAnAcknowledgedTask(t *testing.T) {
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			servers := newKillable(t, l.nodes, l.settings+", syncIntervalMs: 0")
			startAll(t, servers...)
			create(t, "stopped", servers...)
			stopAll(t, servers...)

			startAll(t, servers...)
			awaitTasks(t, servers, "stopped")
			create(t, "killed", servers...)
			for _, s := range servers {
				if s.inFiles(t, "killed") {
					t.Fatal("the task left the memory of the process without a sync; the test proves nothing")
				}
			}
			kill9(t, servers...)

			startAll(t, servers...)
			// A server that has a later task has everything there is to have.
			create(t, "later", servers...)
			awaitTasks(t, servers, "later", "stopped")
			for i, s := range servers {
				if status := s.task("killed"); status != http.StatusNotFound {
					t.Errorf("server %d answers %d for the task that was only in memory, want 404", i+1, status)
				}
				if !s.warned(t, "codeq_storage_unsynced") {
					t.Errorf("server %d does not warn at its start that it syncs nothing", i+1)
				}
				if raft := l.nodes > 1; s.warned(t, "codeq_raft_unsynced") != raft {
					t.Errorf("server %d has Raft: %t, want a warning about its votes only then", i+1, raft)
				}
			}
			stopAll(t, servers...)
		})
	}
}
