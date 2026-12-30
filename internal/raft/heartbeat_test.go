package raft

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// heartbeat is the first message of a new leader to a follower.
func heartbeat(from string, term uint64) *hraft.AppendEntriesRequest {
	return &hraft.AppendEntriesRequest{
		RPCHeader: hraft.RPCHeader{ProtocolVersion: hraft.ProtocolVersionMax, ID: []byte(from), Addr: []byte(from)},
		Term:      term,
	}
}

// followerOnAHeldDisk starts a node that follows nobody yet, on a store whose syncs
// of the write-ahead log wait while disk is closed, and a transport for the leader
// that it is going to hear. Everything ends with the test, the disk opened first.
func followerOnAHeldDisk(t *testing.T) (node *DB, leader *hraft.NetworkTransport, disk *hold.Gate, store *pebbledb.DB) {
	t.Helper()
	disk = new(hold.Gate)
	store, err := pebbledb.Open("store", &pebbledb.Options{
		FS: syncCountingFS{errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
			if op == errorfs.OpFileSync && strings.HasSuffix(path, ".log") {
				disk.Wait()
			}
			return nil
		}))},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	network := &memoryNetwork{}
	node, err = OpenWithPebble(context.Background(), Config{
		Path: t.TempDir(), SelfID: "follower", BindAddr: "follower", StreamLayer: network.join("follower"), FsyncOnCommit: true,
	}, walsync.NewWriter(store, true))
	if err != nil {
		t.Fatal(err)
	}
	leader = hraft.NewNetworkTransport(greeting(network.join("leader"), Config{}), 1, time.Minute, io.Discard)
	t.Cleanup(func() { _ = leader.Close() })
	t.Cleanup(disk.Open)
	return node, leader, disk, store
}

// A heartbeat that is handled beside the main loop of Raft can write the term to
// the store. Here the disk holds that write up while the node closes. The owner of
// the store closes it next, so the node may be closed only when the write is done.
//
// Only a heartbeat of a term that the main loop has heard of is handled there, and
// it writes the term when it ends an election of the node in that term. The node
// here stands in no election, so the test says that the term is known.
func TestCloseWaitsForAHeartbeat(t *testing.T) {
	node, leader, disk, store := followerOnAHeldDisk(t)
	node.trans.(contactTransport).networkTransport.(*sieve).settled.Store(7)
	disk.Close()
	go func() {
		// The answer is lost: the node closes meanwhile.
		_ = leader.AppendEntries("follower", "follower", heartbeat("leader", 7), &hraft.AppendEntriesResponse{})
	}()
	wait.Until(t, wait.DefaultTimeout, "the write of the new term", func() bool { return disk.Waiting() == 1 })

	closed := make(chan error, 1)
	go func() { closed <- node.Close() }()
	trans := node.trans.(contactTransport).networkTransport.(*sieve).networkTransport.(*heartbeatTransport)
	wait.Until(t, wait.DefaultTimeout, "the node to be closed or to wait for the write", func() bool {
		if len(closed) > 0 {
			return true
		}
		if trans.handling.TryRLock() {
			trans.handling.RUnlock()
			return false
		}
		return true
	})
	if len(closed) > 0 {
		t.Error("the node is closed and a heartbeat still writes to its store")
	}
	disk.Open()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if term, err := newStableStore(walsync.NewWriter(store, true)).GetUint64([]byte("CurrentTerm")); err != nil || term != 7 {
		t.Fatalf("stored term %d (%v), want 7", term, err)
	}
}

// The first heartbeat of a term is handled by the main loop of Raft, which writes
// the term. The node may be closed only when that write is done too, and nothing
// that waits for the loop holds the close up after it.
func TestCloseWaitsForAHeartbeatInTheMainLoop(t *testing.T) {
	node, leader, disk, store := followerOnAHeldDisk(t)
	disk.Close()
	go func() {
		// The answer is lost: the node closes meanwhile.
		_ = leader.AppendEntries("follower", "follower", heartbeat("leader", 7), &hraft.AppendEntriesResponse{})
	}()
	wait.Until(t, wait.DefaultTimeout, "the write of the new term", func() bool { return disk.Waiting() == 1 })

	closed := make(chan error, 1)
	go func() { closed <- node.Close() }()
	wait.Until(t, wait.DefaultTimeout, "the node to be closed or to wait for its main loop", func() bool {
		return len(closed) > 0 || node.raft.State() == hraft.Shutdown
	})
	if len(closed) > 0 {
		t.Error("the node is closed and a heartbeat still writes to its store")
	}
	disk.Open()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if term, err := newStableStore(walsync.NewWriter(store, true)).GetUint64([]byte("CurrentTerm")); err != nil || term != 7 {
		t.Fatalf("stored term %d (%v), want 7", term, err)
	}
}

// handlerOf is a transport that hands the test the handler it was given.
type handlerOf struct {
	networkTransport
	handle func(hraft.RPC)
}

func (h *handlerOf) SetHeartbeatHandler(handle func(hraft.RPC)) { h.handle = handle }
func (h *handlerOf) Close() error                               { return io.ErrClosedPipe }

// A connection may have read a heartbeat right before the node closed, and hand
// it over after that.
func TestNoHeartbeatIsHandledAfterClose(t *testing.T) {
	inner := &handlerOf{}
	trans := &heartbeatTransport{networkTransport: inner}
	handled := 0
	trans.SetHeartbeatHandler(func(hraft.RPC) { handled++ })

	inner.handle(hraft.RPC{Command: heartbeat("leader", 7)})
	if handled != 1 {
		t.Fatalf("%d heartbeats handled before the close, want 1", handled)
	}
	for range 2 {
		if err := trans.Close(); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("close: %v, want the error of the transport", err)
		}
	}
	inner.handle(hraft.RPC{Command: heartbeat("leader", 8)})
	if handled != 1 {
		t.Fatal("a heartbeat was handled after the close")
	}
}
