package process

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// killable is a server over a data directory that outlives its process.
type killable struct {
	*running
	dir string
}

// newKillable prepares n servers, which form a Raft cluster when there are
// several. settings go into the persistenceConfig of each.
func newKillable(t *testing.T, n int, settings string) []*killable {
	t.Helper()
	addresses, peers := node.Addresses(t, n), make([]string, n)
	for i, address := range addresses {
		peers[i] = fmt.Sprintf("n%d=%s", i+1, address)
	}
	servers := make([]*killable, n)
	for i := range servers {
		dir := t.TempDir()
		raft := map[string]string{}
		if n > 1 {
			raft = map[string]string{
				"RAFT_ENABLED": "true", "RAFT_BOOTSTRAP": strconv.FormatBool(i == 0),
				"RAFT_SELF_ID": fmt.Sprintf("n%d", i+1), "RAFT_BIND_ADDR": addresses[i], "RAFT_PEERS": strings.Join(peers, ","),
				"RAFT_HEARTBEAT_MS": "300", "RAFT_ELECTION_MS": "300", "RAFT_LEADER_LEASE_MS": "300",
			}
		}
		servers[i] = &killable{dir: dir, running: withFile(t, fmt.Sprintf(`
persistenceConfig: {path: %q%s}
storage: {reserveBytes: 0, admissionMaxUsedFraction: 1}
producerAuthProvider: static
producerAuthConfig: %s
workerAuthProvider: static
workerAuthConfig: %s
`, dir, settings, producerAuthConfig, workerAuthConfig), raft)}
	}
	return servers
}

func startAll(t *testing.T, servers ...*killable) {
	t.Helper()
	for _, s := range servers {
		s.begin(t)
	}
}

// stopAll ends the servers as an orchestrator does.
func stopAll(t *testing.T, servers ...*killable) {
	t.Helper()
	for _, s := range servers {
		if status := s.Signal(syscall.SIGTERM); status != 0 {
			t.Fatalf("exit status %d after SIGTERM", status)
		}
	}
}

// kill9 kills every server before it waits for the first.
func kill9(t *testing.T, servers ...*killable) {
	t.Helper()
	for _, s := range servers {
		s.Send(syscall.SIGKILL)
	}
	for _, s := range servers {
		s.Wait()
	}
}

const (
	syncs    = "codeq_storage_sync_total"
	syncTime = "codeq_storage_sync_duration_seconds"
)

// synced counts the syncs that the server has done in the background.
func (k *killable) synced() float64 { return k.Metrics(syncs).Total(syncs, nil) }

// awaitSync waits until the server has synced again since it had done that many syncs, and has
// nothing left to sync. While there is something, the next sync starts a tenth of a second
// after the last one, or ten times as long after it as that one took (docs/storage-safety.md).
// So one that stays away for longer has nothing to do.
func (k *killable) awaitSync(t *testing.T, before float64) {
	t.Helper()
	done, spent, since, atMost := before, 0.0, time.Now(), time.Duration(0)
	wait.Until(t, runTimeout, "the server to have synced everything", func() bool {
		got := k.Metrics(syncs, syncTime)
		if now := got.Total(syncs, nil); now != done {
			took := got.Total(syncTime+"_sum", nil) - spent
			done, spent, since, atMost = now, spent+took, time.Now(), time.Second+time.Duration(10*took*float64(time.Second))
		}
		return done > before && time.Since(since) > atMost
	})
}

// create has whichever server accepts it create the task.
func create(t *testing.T, id string, servers ...*killable) {
	t.Helper()
	body := fmt.Sprintf(`{"command":"RENDER","payload":{},"taskId":%q}`, id)
	wait.Until(t, runTimeout, "a server to accept "+id, func() bool {
		return slices.ContainsFunc(servers, func(s *killable) bool {
			status, _, err := tryCall(http.MethodPost, s.URL()+"/v1/codeq/tasks", producerToken, body)
			return err == nil && status == http.StatusAccepted
		})
	})
}

// task asks one server for the task and returns the status of the answer.
func (k *killable) task(id string) int {
	status, _, err := tryCall(http.MethodGet, k.URL()+"/v1/codeq/tasks/"+id, producerToken, "")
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
	return slices.ContainsFunc(k.lines(), func(line string) bool { return strings.Contains(line, event) })
}

// By default a cluster keeps what it acknowledges, whatever happens to its
// nodes. The kill comes right after the answer and hits all of them, and the
// sync that would follow the write is off.
func TestAClusterKeepsWhatItAcknowledges(t *testing.T) {
	node.Parallel(t)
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
	t.Parallel()
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			node.Parallel(t)
			servers := newKillable(t, l.nodes, l.settings)
			startAll(t, servers...)
			before := make([]float64, len(servers))
			for i, s := range servers {
				before[i] = s.synced()
			}
			// Four for each of four shards.
			ids := make([]string, 16)
			for i := range ids {
				ids[i] = fmt.Sprintf("acknowledged-%02d", i)
				create(t, ids[i], servers...)
			}
			for i, s := range servers {
				s.awaitSync(t, before[i])
			}
			kill9(t, servers...)
			startAll(t, servers...)
			awaitTasks(t, servers, ids...)
			stopAll(t, servers...)
		})
	}
}

// syncIntervalMs: 0 turns the sync off, and the server warns about it. A clean stop
// loses nothing all the same.
//
// The server in Go keeps what it has not synced in its own memory, so the same kill takes
// the task along, from every node of a cluster at once. That is the control for the test
// above: it can see a loss in every layout. A server that hands each write to the
// system at once loses nothing with its process, and that is right as well.
func TestWithoutTheSyncAKillLosesAnAcknowledgedTask(t *testing.T) {
	t.Parallel()
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			node.Parallel(t)
			servers := newKillable(t, l.nodes, l.settings+", syncIntervalMs: 0")
			startAll(t, servers...)
			create(t, "stopped", servers...)
			stopAll(t, servers...)

			startAll(t, servers...)
			awaitTasks(t, servers, "stopped")
			create(t, "killed", servers...)
			for i, s := range servers {
				if n, counted := s.Metrics(syncTime)[syncTime+"_count"]; !counted || n != 0 {
					t.Errorf("server %d counts its syncs: %t, and has done %v in the background", i+1, counted, n)
				}
			}
			kill9(t, servers...)

			startAll(t, servers...)
			// A server that has a later task has everything there is to have.
			create(t, "later", servers...)
			awaitTasks(t, servers, "later", "stopped")
			for i, s := range servers {
				if status := s.task("killed"); status != http.StatusNotFound && (status != http.StatusOK || s.InGo()) {
					t.Errorf("server %d answers %d for the task that it has not synced", i+1, status)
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
