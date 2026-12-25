package raft

import (
	"context"
	"errors"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// future is a raft.Apply that has ended. index is 0 for an entry that never
// entered the log.
type future struct {
	err      error
	index    uint64
	response any
}

func (f future) Error() error  { return f.err }
func (f future) Index() uint64 { return f.index }
func (f future) Response() any { return f.response }

func TestApplyResultSeparatesNotWrittenFromUnknown(t *testing.T) {
	diskFull := errors.New("no space left on device")
	for _, tc := range []struct {
		name      string
		future    future
		want      *domain.Error
		notLeader bool
	}{
		{"committed and applied", future{index: 7}, nil, false},
		{"applied with a value", future{index: 7, response: 3}, nil, false},
		{"not the leader", future{err: hraft.ErrNotLeader}, domain.ErrLeaderUnavailable, true},
		{"the leadership is being transferred", future{err: hraft.ErrLeadershipTransferInProgress}, domain.ErrLeaderUnavailable, false},
		{"the leader loop did not take it in time", future{err: hraft.ErrEnqueueTimeout}, domain.ErrLeaderUnavailable, false},
		{"shut down before", future{err: hraft.ErrRaftShutdown}, domain.ErrLeaderUnavailable, false},
		{"leadership lost while committing", future{err: hraft.ErrLeadershipLost, index: 7}, domain.ErrOutcomeUnknown, false},
		{"the log could not store it", future{err: diskFull, index: 7}, domain.ErrOutcomeUnknown, false},
		{"shut down after the commit", future{err: hraft.ErrRaftShutdown, index: 7}, domain.ErrOutcomeUnknown, false},
		{"a snapshot replaced the log", future{err: hraft.ErrAbortedByRestore, index: 7}, domain.ErrOutcomeUnknown, false},
		{"committed and not applied here", future{index: 7, response: diskFull}, domain.ErrOutcomeUnknown, false},
	} {
		err := applyResult(tc.future)
		if tc.want == nil {
			if err != nil {
				t.Errorf("%s: %v, want no error", tc.name, err)
			}
			continue
		}
		if domain.CodeOf(err) != tc.want.Code || !errors.Is(err, tc.want) {
			t.Errorf("%s: %v has code %q, want %q", tc.name, err, domain.CodeOf(err), tc.want.Code)
		}
		if errors.Is(err, ErrNotLeader) != tc.notLeader {
			t.Errorf("%s: errors.Is(%v, ErrNotLeader) = %v, want %v", tc.name, err, !tc.notLeader, tc.notLeader)
		}
		cause := tc.future.err
		if cause == nil {
			cause = diskFull
		}
		if !tc.notLeader && !errors.Is(err, cause) {
			t.Errorf("%s: %v lost its cause %v", tc.name, err, cause)
		}
	}
}

// TestClosedNodeRefusesEveryWrite: a node that does not lead writes nothing,
// and says so with a code and with ErrNotLeader.
func TestClosedNodeRefusesEveryWrite(t *testing.T) {
	d := openSingleNodeDB(t)
	batch := d.Batch()
	if err := batch.Set([]byte("k"), []byte("v"), nil); err != nil {
		t.Fatal(err)
	}
	repr := append([]byte(nil), batch.Repr()...)
	if err := batch.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.raft.Shutdown().Error(); err != nil {
		t.Fatal(err)
	}

	for name, write := range map[string]func() error{
		"Set":       func() error { return d.Set([]byte("k"), []byte("v")) },
		"Delete":    func() error { return d.Delete([]byte("k")) },
		"Replicate": func() error { return d.Replicate(repr) },
		"Barrier":   func() error { return d.Barrier(context.Background()) },
		"CommitBatch": func() error {
			b := d.Batch()
			defer b.Close()
			if err := b.Set([]byte("k"), []byte("v"), pebbledb.NoSync); err != nil {
				return err
			}
			return d.CommitBatch(b)
		},
	} {
		err := write()
		if !errors.Is(err, ErrNotLeader) || domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code {
			t.Errorf("%s: %v (code %q), want ErrNotLeader with leader_unavailable", name, err, domain.CodeOf(err))
		}
	}
	if found, err := d.Has([]byte("k")); err != nil || found {
		t.Errorf("a refused write is stored: %v, %v", found, err)
	}
}
