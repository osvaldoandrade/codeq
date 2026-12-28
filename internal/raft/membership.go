package raft

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// Member is one server in the configuration of a Raft group.
type Member struct {
	ID string
	// Addr is the Raft address the other members dial.
	Addr string
	// Voter says whether the member counts for the quorum. One that does not
	// receives the log all the same.
	Voter bool
}

// MemberStatus is a member as the leader of the group sees it.
type MemberStatus struct {
	Member
	// Answers says that the member has answered the leader a moment ago. It
	// holds for the leader itself. It does not say that the member receives
	// the log: heartbeats go their own way, and one that gets nothing else
	// goes on answering them.
	Answers bool
	// LastContact is when it last answered this leader, or zero when it never
	// has, and LastLog the last entry it had in its log then.
	LastContact time.Time
	LastLog     uint64
}

// Survey is a group as its leader sees it.
type Survey struct {
	// LastIndex is the last entry in the log of the leader.
	LastIndex uint64
	// Members holds every member, voter or not, in the order of their IDs.
	Members []MemberStatus
}

// Progress says how far this node is with the log of its group.
type Progress struct {
	Term uint64
	// LastIndex is the last entry in its log, and AppliedIndex the last one
	// its store holds.
	LastIndex, AppliedIndex uint64
}

// ChangeRefusedError reports a change of the members that Raft did not make,
// although this node leads: the configuration is not the one the change was
// decided on any more, or the change would leave one that is not valid. The
// change is not in the log and never will be. Whoever wanted it looks at the
// members again and decides again.
type ChangeRefusedError struct {
	Cause error
}

func (e *ChangeRefusedError) Error() string {
	return "raft: the change of the members was refused: " + e.Cause.Error()
}

// Unwrap returns what Raft says about it.
func (e *ChangeRefusedError) Unwrap() error { return e.Cause }

// NotVoterError reports a transfer of the leadership to a node that cannot
// lead: it is no voter of the group.
type NotVoterError struct {
	ID string
}

func (e *NotVoterError) Error() string {
	return fmt.Sprintf("raft: %s is no voter of the group", e.ID)
}

// TransferError reports a leadership that did not arrive where it was sent.
// The group has a leader or elects one, and the transfer can be tried again.
type TransferError struct {
	To    string
	Cause error
}

func (e *TransferError) Error() string {
	return fmt.Sprintf("raft: the leadership did not go to %s: %v", e.To, e.Cause)
}

// Unwrap returns what stopped the transfer.
func (e *TransferError) Unwrap() error { return e.Cause }

// errLeaderStays refuses to take the leader out of the voters. It would commit
// the change and step down, and the group would wait for an election.
var errLeaderStays = errors.New("the node leads the group; its leadership has to be transferred first")

// answerWindow is how long a member may be silent before it counts as not
// answering. A leader sends a heartbeat at least every fifth of the heartbeat
// timeout. The floor keeps a busy machine with short timeouts from declaring
// members gone.
func (c Config) answerWindow() time.Duration {
	return max(c.heartbeat(), time.Second)
}

// Configuration returns the members of the latest configuration this node
// has, in the order of their IDs. The last change to it may not be committed
// yet. It is empty on a node that was never a member.
func (d *DB) Configuration() ([]Member, error) {
	f := d.raft.GetConfiguration()
	if err := f.Error(); err != nil {
		return nil, fmt.Errorf("raft configuration: %w", err)
	}
	return membersOf(f.Configuration()), nil
}

func membersOf(c hraft.Configuration) []Member {
	members := make([]Member, len(c.Servers))
	for i, s := range c.Servers {
		members[i] = Member{ID: string(s.ID), Addr: string(s.Address), Voter: s.Suffrage == hraft.Voter}
	}
	slices.SortFunc(members, func(a, b Member) int { return strings.Compare(a.ID, b.ID) })
	return members
}

// member returns the member with an ID, if the group has it.
func (d *DB) member(id string) (Member, bool, error) {
	members, err := d.Configuration()
	if err != nil {
		return Member{}, false, err
	}
	i := slices.IndexFunc(members, func(m Member) bool { return m.ID == id })
	if i < 0 {
		return Member{}, false, nil
	}
	return members[i], true, nil
}

// Standing returns what this node is in the group, by the latest configuration
// it has. It is cheap enough to ask for every request.
func (d *DB) Standing() membership.Standing {
	servers := d.raft.GetConfiguration().Configuration().Servers
	i := slices.IndexFunc(servers, func(s hraft.Server) bool { return string(s.ID) == d.cfg.SelfID })
	return membership.StandingIn(len(servers), i >= 0, i >= 0 && servers[i].Suffrage == hraft.Voter)
}

// Progress returns how far this node is with the log. It answers after Close too.
func (d *DB) Progress() Progress {
	return Progress{Term: d.raft.CurrentTerm(), LastIndex: d.raft.LastIndex(), AppliedIndex: d.fsm.holdsUpTo(d.raft.AppliedIndex())}
}

// Survey tells how far the log of every member is. It returns once each of
// them has the entry, or when the ones that do not have had time to get it.
// enough, when not nil, ends it earlier: it says of a survey whether that one
// will do.
//
// Whoever decides something from a survey writes an entry first and asks for
// that one: a member that has it receives the log, which an answer alone does
// not prove. Whoever only shows the members asks for entry 0.
//
// Only the leader knows. Another node gets the error of a write that was not
// made.
func (d *DB) Survey(ctx context.Context, entry uint64, enough func(Survey) bool) (Survey, error) {
	term, asked := d.LeadershipEpoch(), time.Now()
	for {
		if !d.leads(term) {
			return Survey{}, notWritten(ErrNotLeader)
		}
		survey, settled, err := d.look(term, entry, asked)
		if err != nil || settled || enough != nil && enough(survey) {
			return survey, err
		}
		select {
		case <-ctx.Done():
			return Survey{}, ctx.Err()
		case <-time.After(surveyPoll):
		}
	}
}

// surveyPoll separates two looks at the answers.
const surveyPoll = 5 * time.Millisecond

// leads reports whether this node holds the leadership of a term.
func (d *DB) leads(term uint64) bool { return d.IsLeader() && d.LeadershipEpoch() == term }

// look builds a survey from the answers so far. It is settled when every
// member has the entry, or when the time to get it is over. That time starts
// when somebody asks for the entry, and not before the first request of the
// leadership: a leader that has just been elected has not heard from anybody.
func (d *DB) look(term, entry uint64, asked time.Time) (survey Survey, settled bool, err error) {
	members, err := d.Configuration()
	if err != nil {
		return Survey{}, false, err
	}
	now, window := time.Now(), d.cfg.answerWindow()
	survey = Survey{LastIndex: d.raft.LastIndex(), Members: make([]MemberStatus, len(members))}
	settled = true
	for i, m := range members {
		if m.ID == d.cfg.SelfID {
			survey.Members[i] = MemberStatus{Member: m, Answers: true, LastContact: now, LastLog: survey.LastIndex}
			continue
		}
		last, began := d.contacts.in(term, m.ID)
		survey.Members[i] = MemberStatus{Member: m, Answers: now.Sub(last.at) < window, LastContact: last.at, LastLog: last.lastLog}
		if !last.at.IsZero() && last.lastLog >= entry {
			continue
		}
		if began.IsZero() {
			began = now
		}
		if entry > 0 && began.Before(asked) {
			began = asked
		}
		settled = settled && now.Sub(began) >= window
	}
	return survey, settled, nil
}

// FenceConfiguration writes the members of the group into the log again, as
// they are, and returns the index of that entry. A change made with after set
// to it takes effect only if nothing has changed the members since. So whoever
// is about to change them fences first, looks at them second and decides
// third: any change that was decided earlier, by a node that has lost its
// leadership meanwhile for example, is refused from then on.
//
// Raft does not tell the index of a configuration except to the one who has
// just written it, which is why the fence is a write.
func (d *DB) FenceConfiguration(ctx context.Context) (uint64, error) {
	self, found, err := d.member(d.cfg.SelfID)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, notWritten(ErrNotLeader)
	}
	// Adding a member again as a non-voter leaves its vote alone and sets the
	// address it has.
	return d.AddNonvoter(ctx, self.ID, self.Addr, 0)
}

// AddNonvoter adds a member that receives the log and does not vote. For a
// member the group already has it only sets the address. after, when not zero,
// is the index of the configuration the change was decided on. The result is
// the index of the new one, once it is committed. Every failure is an
// ApplyError, as for a write, or a ChangeRefusedError.
func (d *DB) AddNonvoter(ctx context.Context, id, addr string, after uint64) (uint64, error) {
	return d.change(ctx, func(enqueue time.Duration) hraft.IndexFuture {
		return d.raft.AddNonvoter(hraft.ServerID(id), hraft.ServerAddress(addr), after, enqueue)
	})
}

// AddVoter makes a member vote, and adds it when the group does not have it.
// See AddNonvoter for after and the results.
func (d *DB) AddVoter(ctx context.Context, id, addr string, after uint64) (uint64, error) {
	return d.change(ctx, func(enqueue time.Duration) hraft.IndexFuture {
		return d.raft.AddVoter(hraft.ServerID(id), hraft.ServerAddress(addr), after, enqueue)
	})
}

// DemoteVoter takes the vote of a member away and keeps the member. See
// AddNonvoter for after and the results.
func (d *DB) DemoteVoter(ctx context.Context, id string, after uint64) (uint64, error) {
	if id == d.cfg.SelfID {
		return 0, &ChangeRefusedError{Cause: errLeaderStays}
	}
	return d.change(ctx, func(enqueue time.Duration) hraft.IndexFuture {
		return d.raft.DemoteVoter(hraft.ServerID(id), after, enqueue)
	})
}

// RemoveServer takes a member out of the group. A member the group does not
// have is no error. See AddNonvoter for after and the results.
func (d *DB) RemoveServer(ctx context.Context, id string, after uint64) (uint64, error) {
	if id == d.cfg.SelfID {
		return 0, &ChangeRefusedError{Cause: errLeaderStays}
	}
	return d.change(ctx, func(enqueue time.Duration) hraft.IndexFuture {
		return d.raft.RemoveServer(hraft.ServerID(id), after, enqueue)
	})
}

// change runs one change of the members and waits until it is committed. Raft
// takes one at a time: a change waits for the one before.
func (d *DB) change(ctx context.Context, request func(enqueue time.Duration) hraft.IndexFuture) (uint64, error) {
	if !d.IsLeader() {
		return 0, notWritten(ErrNotLeader)
	}
	if err := ctx.Err(); err != nil {
		return 0, notWritten(err)
	}
	f := request(d.enqueueTimeout(ctx))
	if err := await(ctx, f); err != nil {
		if ctx.Err() != nil {
			// The index of the change must not be read before it has ended.
			return 0, outcomeUnknown(fmt.Errorf("raft: change the members: %w", ctx.Err()))
		}
		return 0, changeFailed(f, err)
	}
	return f.Index(), nil
}

// enqueueTimeout is how long a change waits for its turn.
func (d *DB) enqueueTimeout(ctx context.Context) time.Duration {
	timeout := d.cfg.applyTimeout()
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, max(time.Until(deadline), time.Millisecond))
	}
	return timeout
}

// await waits for a future of Raft, for as long as the context lasts.
func await(ctx context.Context, f hraft.Future) error {
	done := make(chan error, 1)
	// goroutine: ends when Raft answers, which it does at the latest when this
	// node stops to lead or closes.
	go func() { done <- f.Error() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// changeFailed names the failure of a change that has ended. As for a write
// (applyResult), a change with an index is in the log and may still be
// committed, and one without was never written. Raft gives the reasons that
// have to do with this node as values. What is left is its verdict on the
// change itself.
func changeFailed(f hraft.IndexFuture, err error) error {
	switch {
	case f.Index() != 0:
		return outcomeUnknown(fmt.Errorf("raft: change the members: %w", err))
	case errors.Is(err, hraft.ErrNotLeader):
		return notWritten(ErrNotLeader)
	case errors.Is(err, hraft.ErrEnqueueTimeout), errors.Is(err, hraft.ErrLeadershipTransferInProgress), errors.Is(err, hraft.ErrRaftShutdown):
		return notWritten(fmt.Errorf("raft: change the members: %w", err))
	default:
		return &ChangeRefusedError{Cause: err}
	}
}

// TransferLeadership hands the leadership of the group to one of its voters
// and returns once that voter leads. It elects itself at once, so nobody waits
// for an election timeout. Writes are refused as not written meanwhile.
//
// The caller has to know that the voter answers and has the log: Raft refuses
// writes for as long as it tries to reach the voter. A failure other than a
// NotVoterError is a TransferError or, when this node does not lead, the error
// of a write that was not made.
func (d *DB) TransferLeadership(ctx context.Context, to string) error {
	if !d.IsLeader() {
		return notWritten(ErrNotLeader)
	}
	if to == d.cfg.SelfID {
		return nil
	}
	target, found, err := d.member(to)
	if err != nil {
		return err
	}
	if !found || !target.Voter {
		return &NotVoterError{ID: to}
	}
	if err := await(ctx, d.raft.LeadershipTransferToServer(hraft.ServerID(target.ID), hraft.ServerAddress(target.Addr))); err != nil {
		if errors.Is(err, hraft.ErrNotLeader) {
			return notWritten(ErrNotLeader)
		}
		return &TransferError{To: to, Cause: err}
	}
	return d.awaitLeader(ctx, to)
}

// awaitLeader waits until this node sees a leader after it has given the
// leadership up, and reports one that is not the voter it was meant for.
func (d *DB) awaitLeader(ctx context.Context, want string) error {
	for {
		id, _ := d.LeaderInfo()
		switch {
		case id == want:
			return nil
		case id == "", id == d.cfg.SelfID && !d.IsLeader():
			// The election is on, or this node has not cleared its own name yet.
		default:
			return &TransferError{To: want, Cause: fmt.Errorf("the group has elected %s", id)}
		}
		select {
		case <-ctx.Done():
			return &TransferError{To: want, Cause: ctx.Err()}
		case <-time.After(surveyPoll):
		}
	}
}
