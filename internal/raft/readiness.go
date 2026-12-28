package raft

import (
	"context"
	"errors"
	"fmt"
	"time"

	hraft "github.com/hashicorp/raft"
)

// VerifyReadiness asks the current leader to obtain fresh peer acknowledgements.
// Local IsLeader/LeaderInfo alone are insufficient after a network partition.
func (d *DB) VerifyReadiness(ctx context.Context) error {
	future := d.raft.VerifyLeader()
	result := make(chan error, 1)
	go func() { result <- future.Error() }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// confirmWait bounds one confirmation of the leadership. A majority answers a
// heartbeat within a round trip, and a leader that reaches nobody gives up by
// its lease long before this. The bound is for a node whose clock stands
// still, which never gives up by itself.
const confirmWait = 2 * time.Second

// confirmPause is how long a confirmation waits for the answers of the voters
// before it makes the members send again. It keeps a leader that only members
// without a vote answer from asking them as fast as they answer.
const confirmPause = 5 * time.Millisecond

// SoleVoter reports whether this node is the only voter of its group. Nobody
// can elect another leader without a change of the members, and only this
// node can make one, so its leadership needs no confirmation.
func (d *DB) SoleVoter() bool {
	if d == nil || d.raft == nil {
		return false
	}
	voters, heard, err := d.heardAfter(0, 0)
	return err == nil && voters == 1 && heard == 1
}

// ConfirmLeadership returns nil once a majority of the voters has taken this
// node for the leader after the call began. Until then the node only believes
// that it leads: one whose process stood still, or that the others cannot
// reach, goes on believing it while they have elected another, and a read of
// its store misses what that leader has written. It writes nothing, so a
// failure is an ApplyError with domain.ErrLeaderUnavailable.
//
// VerifyLeader of hashicorp/raft sends a heartbeat to every member at once
// and ends this leadership when one refuses it. Its count alone does not
// hold. It takes the next answer of each member, also the answer to a
// heartbeat that left before the call: a node that wakes up finds such
// answers waiting, from voters that have moved on since. And it takes the
// answer of a member without a vote, which has no say in who leads. So this
// counts the voters that accepted a request sent after the call began
// (contacts). While they are no majority it looks again with every answer
// that comes in, and makes the members send again after a pause. No clock is
// involved in the answer.
func (d *DB) ConfirmLeadership(ctx context.Context) error {
	if d == nil || d.raft == nil {
		return errors.New("raft: db not open")
	}
	term := d.LeadershipEpoch()
	if !d.leads(term) {
		return notWritten(ErrNotLeader)
	}
	ctx, cancel := context.WithTimeout(ctx, confirmWait)
	defer cancel()
	after := d.contacts.now()
	for {
		// A leadership that ends while this waits here ends the wait: Raft
		// fails the verification at once.
		if err := await(ctx, d.raft.VerifyLeader()); err != nil {
			return unconfirmed(err)
		}
		if done, err := d.confirmedSince(ctx, term, after); done {
			return err
		}
	}
}

// confirmedSince looks whether a majority of the voters has accepted a
// request numbered above after, now and with every answer that is noted
// until confirmPause is over. done is false when the pause ended without one:
// the verification before it ended on answers that do not count here, and the
// members have to be asked again.
func (d *DB) confirmedSince(ctx context.Context, term, after uint64) (done bool, err error) {
	var pause <-chan time.Time
	for {
		noted := d.contacts.next()
		voters, heard, err := d.heardAfter(term, after)
		switch {
		case err != nil:
			return true, unconfirmed(err)
		case !d.leads(term):
			return true, notWritten(ErrNotLeader)
		case heard > voters/2:
			return true, nil
		}
		if pause == nil {
			timer := time.NewTimer(confirmPause)
			defer timer.Stop()
			pause = timer.C
		}
		select {
		case <-ctx.Done():
			return true, unconfirmed(ctx.Err())
		case <-noted:
		case <-pause:
			return false, nil
		}
	}
}

// heardAfter counts the voters of the group, and those of them that accepted,
// in a leadership, a request numbered above after. This node counts when it
// is a voter.
func (d *DB) heardAfter(term, after uint64) (voters, heard int, err error) {
	f := d.raft.GetConfiguration()
	if err := f.Error(); err != nil {
		return 0, 0, fmt.Errorf("raft configuration: %w", err)
	}
	for _, s := range f.Configuration().Servers {
		if s.Suffrage != hraft.Voter {
			continue
		}
		voters++
		if string(s.ID) == d.cfg.SelfID || d.contacts.acceptedAfter(term, s.ID, after) {
			heard++
		}
	}
	return voters, heard, nil
}

// unconfirmed names the failure of a confirmation. Nothing was written, so
// whatever the reason, the caller may send its request to another node.
func unconfirmed(err error) error {
	if errors.Is(err, hraft.ErrNotLeader) || errors.Is(err, hraft.ErrLeadershipLost) {
		return notWritten(ErrNotLeader)
	}
	return notWritten(fmt.Errorf("raft: confirm the leadership: %w", err))
}
