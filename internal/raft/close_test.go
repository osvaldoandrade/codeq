package raft

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// answers waits for n outcomes of writes and returns them. A write without one hangs.
func answers(t *testing.T, outcomes <-chan error, n int) []error {
	t.Helper()
	timeout := time.After(wait.DefaultTimeout)
	got := make([]error, 0, n)
	for len(got) < n {
		select {
		case err := <-outcomes:
			got = append(got, err)
		case <-timeout:
			t.Fatalf("%d of %d writes got no answer", n-len(got), n)
		}
	}
	return got
}

// When Raft shuts down it forgets the entries that are committed and that the state
// machine has not taken yet. Whoever waits for one of them is told that its outcome is
// not known, and the node does not hang.
func TestAWriteDoesNotOutliveTheNode(t *testing.T) {
	var apply hold.Gate
	ctx, cancel := context.WithTimeout(t.Context(), wait.DefaultTimeout)
	defer cancel()
	d, err := Open(ctx, Config{
		Path: t.TempDir(), SelfID: durableRaftNodeID, BindAddr: durableRaftBindAddr, Bootstrap: true,
		HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10, ApplyTimeout: 2 * time.Second,
		BeforeApply: func(uint64) { apply.Wait() },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(d.WaitLeader(ctx), d.Set([]byte("codeq/first"), nil)); err != nil {
		t.Fatal(errors.Join(err, d.Close()))
	}

	// Raft takes the next entry or its own end by chance. With so many entries one is
	// left over in practice always.
	const writes = 20
	apply.Close()
	written := d.raft.LastIndex()
	outcomes := make(chan error, writes+1)
	for i := range writes {
		go func() { outcomes <- d.Set(fmt.Appendf(nil, "codeq/%d", i), nil) }()
	}
	go func() { outcomes <- d.Barrier(ctx) }()
	wait.Until(t, wait.DefaultTimeout, "the entries to be committed", func() bool {
		return apply.Waiting() == 1 && d.raft.CommitIndex() == written+writes+1
	})
	closed := make(chan error, 1)
	go func() { closed <- d.Close() }()
	wait.Until(t, wait.DefaultTimeout, "Raft to shut down", func() bool { return d.raft.State() == hraft.Shutdown })
	apply.Open()

	for _, err := range answers(t, outcomes, writes+1) {
		if err != nil && domain.CodeOf(err) == "" {
			t.Errorf("a write ended with %v, which says nothing about its outcome", err)
		}
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

// A batch that comes while the node closes can get into the queue after the last one
// was taken out of it.
func TestABatchThatComesTooLateIsRefused(t *testing.T) {
	d := openSingleNodeDB(t)
	close(d.stopCh)
	<-d.applyStopped
	// It gets into the queue by chance, so one try proves nothing.
	const tries = 30
	outcomes := make(chan error, tries)
	for i := range tries {
		go func() { outcomes <- d.Replicate(setRepr(d, fmt.Sprintf("codeq/%d", i))) }()
	}
	for _, err := range answers(t, outcomes, tries) {
		if !errors.Is(err, errClosing) || !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Fatalf("a batch on a node that closes: %v, want leader_unavailable", err)
		}
	}
}
