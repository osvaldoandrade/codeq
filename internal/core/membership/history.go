package membership

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

// History is what a cluster has been through. Each time it goes on without members
// that were lost for good, what it writes from then on is not what those have, and
// they can come back with the data from before. The same holds for a node that was
// removed earlier, and for one that is left and that nobody has told. So only nodes
// with the same history may decide something together.
type History struct {
	// Began is the first Raft term of its groups when the cluster began with a
	// backup, and zero when it began empty. See Begin.
	Began uint64 `json:"began,omitempty"`
	// Losses are the members that the cluster has gone on without, in order. One
	// that was added again and lost again is there twice.
	Losses []string `json:"losses,omitempty"`
	// Stayed are the members that it went on with the last time, in order.
	Stayed []string `json:"stayed,omitempty"`
	// Phase is how far this node is with that.
	Phase Phase `json:"phase,omitempty"`
}

// Phase is how far a node is with going on without lost members. The empty one is
// the end.
type Phase string

const (
	// Recovering says that some of its groups can still have the lost members.
	Recovering Phase = "recovering"
	// Awaiting says that all of its groups go on, and that it has not seen the
	// same of every other member that stayed.
	Awaiting Phase = "awaiting"
)

// termsPerLoss is how many Raft terms there are from one loss to the next. No group
// holds so many elections: at one a second that takes two years. It must not be much
// more either. As a time (Begin) it is about a minute, and a cluster that is restored
// once more has to begin later than the last one, which may have gone on without lost
// members since.
//
// A term has 64 bits, and nothing brings a cluster to the end of them. The time of a
// restore is 1.8e15 now, an election adds one, and a loss this many: that leaves room
// for more than two hundred billion losses. The numbers of JSON and of a metric are
// exact up to 2^53. That leaves a hundred million losses, or the time until 2255.
const termsPerLoss = 1 << 26

// Since returns the first Raft term of the groups in this history. Every term from
// before the last loss is a lower one, so a request, and an entry in a log, tell by
// their term when they are from before it.
func (h History) Since() uint64 { return h.Began + uint64(len(h.Losses))*termsPerLoss }

// Begin returns the history of a cluster that begins with a backup. captured is the
// highest term that the backup names.
//
// The cluster that the backup was taken of had the same nodes at the same addresses,
// and they can come back like members that were lost. So can those of a cluster that
// was restored earlier. The new one begins in a later term than any of them: that is
// the time in microseconds since 1970, and no group holds a million elections a
// second. So the second of two restores in one second is ahead of the first, too.
//
// The clock can be wrong. The terms of the cluster in the backup may then be later than
// the time, if it was restored itself, and it has held elections since the capture. The
// new one still begins as far behind the capture as after a loss, which is later than
// all of them. Only the order of two restores that do not follow from each other is
// lost with the clock. Two of the same backup begin in the same term when both times
// are before the capture. And after a restore with a clock that was ahead, one of an
// older backup begins in an earlier term, until that time has come. The nodes of the
// one, if any are left, can then take part in the other.
func Begin(now time.Time, captured uint64) History {
	return History{Began: max(uint64(max(now.UnixMicro(), 0)), captured+termsPerLoss)}
}

// Recovered returns the history once all groups of this node go on. When others
// have stayed, it waits for them: the node that elects a leader first with members
// that have not gone on yet moves their logs, and then they never do.
func (h History) Recovered() History {
	h.Phase = ""
	if len(h.Stayed) > 1 {
		h.Phase = Awaiting
	}
	return h
}

// Start is what a node knows when it starts.
type Start struct {
	// Own is what it says about itself. Answers are what others say who were
	// asked, by the ID or the address they were asked under.
	Own     clusterversion.Report
	Answers map[string]clusterversion.Report
	// Told is what an operator has told this node while it ran.
	Told Recovery
	// Groups reads what is left of its groups.
	Groups func() ([]Stalled, error)
	Now    time.Time
}

// Next returns the history that a node goes on with. That is a new one, in the
// phase Recovering, when an operator has told the node to go on without lost
// members or when others that count on it have done so already. void is why it does
// not do what it was told, or "".
//
// An error keeps the node from starting. Its data stays as it is.
func (h History) Next(s Start) (next History, void string, err error) {
	missed, err := Missed(s.Own, s.Answers)
	told := beyond(s.Told.Lost, missed)
	if err != nil || len(missed)+len(told) == 0 {
		return h, "", err
	}
	groups, err := s.Groups()
	if err != nil {
		return h, "", err
	}
	if len(told) > 0 {
		if void = s.void(told, groups); void != "" {
			told = nil
		}
	}
	lost := AddLosses(missed, told)
	if len(lost) == 0 {
		return h, void, nil
	}
	next = History{Began: h.Began, Losses: AddLosses(h.Losses, lost), Stayed: Staying(groups, lost), Phase: Recovering}
	if err := next.check(s, lost); err != nil {
		return h, void, err
	}
	return next, void, nil
}

// void returns why the node does not leave the members behind that it was told to.
func (s Start) void(told []string, groups []Stalled) string {
	for _, id := range told {
		if r, answers := s.Answers[id]; answers && !isLost(id, s.Own.ClusterID, r) {
			return id + " answers"
		}
	}
	return s.Told.Void(Ends(groups), s.Now)
}

// check returns an error when this node must not go on: another one has done so
// already with other members than this one would, or this one has no vote.
func (h History) check(s Start, lost []string) error {
	for _, other := range sorted(s.Answers) {
		if other.ClusterID != s.Own.ClusterID || len(beyond(other.Losses, s.Own.Losses)) == 0 {
			continue
		}
		theirs := slices.DeleteFunc(slices.Clone(other.Stayed), func(id string) bool { return slices.Contains(lost, id) })
		if !slices.Equal(theirs, h.Stayed) {
			return &DividedError{ID: s.Own.NodeID, Stay: h.Stayed, Other: other.NodeID, OtherStay: theirs}
		}
	}
	if !slices.Contains(h.Stayed, s.Own.NodeID) {
		return &NotLostError{ID: strings.Join(lost, ", "), Reason: s.Own.NodeID + " has no vote in one of the groups and may lack a part of its state"}
	}
	return nil
}

// Missed returns the losses that other nodes of the cluster know of and this one
// does not: they have gone on without those members and count on it to do the same.
//
// When they do not count on it, the cluster has gone on without this node, and the
// error says so. It was given up for lost, or it had been removed or had no vote.
func Missed(own clusterversion.Report, answers map[string]clusterversion.Report) (losses []string, err error) {
	for _, other := range sorted(answers) {
		if other.ClusterID != own.ClusterID {
			continue
		}
		more := beyond(other.Losses, own.Losses)
		if len(more) == 0 {
			continue
		}
		if slices.Contains(more, own.NodeID) || !slices.Contains(other.Stayed, own.NodeID) {
			return nil, &LeftBehindError{ID: own.NodeID, By: other.NodeID}
		}
		losses = AddLosses(losses, beyond(more, losses))
	}
	return losses, nil
}

// Unseen returns the members that stayed with this node and do not say so
// themselves, with the same losses and the same members. One that does not answer
// is among them.
func Unseen(own clusterversion.Report, answers map[string]clusterversion.Report) []string {
	return slices.DeleteFunc(slices.Clone(own.Stayed), func(id string) bool {
		if id == own.NodeID {
			return true
		}
		for _, other := range answers {
			if other.NodeID == id && other.ClusterID == own.ClusterID && slices.Equal(other.Losses, own.Losses) && slices.Equal(other.Stayed, own.Stayed) {
				return true
			}
		}
		return false
	})
}

// sorted returns the answers in the order of whom was asked.
func sorted(answers map[string]clusterversion.Report) []clusterversion.Report {
	reports := make([]clusterversion.Report, 0, len(answers))
	for _, asked := range slices.Sorted(maps.Keys(answers)) {
		reports = append(reports, answers[asked])
	}
	return reports
}

// AddLosses puts two lists of losses together.
func AddLosses(losses, more []string) []string {
	return slices.Sorted(slices.Values(slices.Concat(losses, more)))
}

// beyond returns the losses that are not among the known ones, each as often as
// that.
func beyond(losses, known []string) []string {
	known = slices.Clone(known)
	return slices.DeleteFunc(slices.Clone(losses), func(id string) bool {
		i := slices.Index(known, id)
		if i >= 0 {
			known = slices.Delete(known, i, i+1)
		}
		return i >= 0
	})
}
