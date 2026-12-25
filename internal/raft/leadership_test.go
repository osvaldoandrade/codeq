package raft

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// setRepr is a batch that sets one key, as a repository submits it.
func setRepr(d *DB, key string) []byte {
	b := d.Batch()
	defer b.Close()
	_ = b.Set([]byte(key), []byte("v"), nil)
	return bytes.Clone(b.Repr())
}

// The epoch tells one leadership from the next, also across a restart.
func TestLeadershipEpochGrowsWithEveryLeadership(t *testing.T) {
	cfg := Config{
		Path: t.TempDir(), SelfID: durableRaftNodeID, BindAddr: durableRaftBindAddr, Bootstrap: true,
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeout: 2 * time.Second,
	}
	last := uint64(0)
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		d, err := Open(ctx, cfg)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		err = d.WaitLeader(ctx)
		epoch := d.LeadershipEpoch()
		_ = d.Close()
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if epoch <= last {
			t.Fatalf("epoch %d follows epoch %d", epoch, last)
		}
		last = epoch
	}
}

// A batch waits behind the proposal in progress. If the leadership it was
// decided under ends meanwhile, it must not be proposed in the next one,
// although the node leads again: another leader may have written in between.
func TestBatchOfAnEarlierLeadershipIsNotProposed(t *testing.T) {
	var apply hold.Gate
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := Open(ctx, Config{
		Path: t.TempDir(), SelfID: durableRaftNodeID, BindAddr: durableRaftBindAddr, Bootstrap: true,
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeout: 2 * time.Second,
		BeforeApply: func(uint64) { apply.Wait() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.WaitLeader(ctx); err != nil {
		t.Fatal(err)
	}
	submit := func(key string, term uint64) chan error {
		req := &applyReq{repr: setRepr(d, key), term: term, done: make(chan error, 1)}
		d.applyCh <- req
		return req.done
	}
	// It was never written, so whoever sent it may send it again.
	refused := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrNotLeader) || !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Fatalf("batch of an earlier leadership: %v, want ErrNotLeader with leader_unavailable", err)
		}
	}
	term := d.LeadershipEpoch()

	// Alone at the head of the queue.
	refused(<-submit("codeq/stale-first", term-1))
	// Behind a proposal, together with a batch of this leadership.
	apply.Close()
	first := submit("codeq/first", term)
	wait.Until(t, wait.DefaultTimeout, "the proposal to reach the state machine", func() bool { return apply.Waiting() == 1 })
	stale, current := submit("codeq/stale-second", term-1), submit("codeq/current", term)
	apply.Open()
	if err := errors.Join(<-first, <-current); err != nil {
		t.Fatalf("batches of this leadership: %v", err)
	}
	refused(<-stale)
	for key, want := range map[string]error{
		"codeq/first": nil, "codeq/current": nil,
		"codeq/stale-first": pebbledb.ErrNotFound, "codeq/stale-second": pebbledb.ErrNotFound,
	} {
		if _, err := d.Get([]byte(key)); !errors.Is(err, want) {
			t.Errorf("get %s: %v, want %v", key, err, want)
		}
	}
}
