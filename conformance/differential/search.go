package differential

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// rotation is how the sequences share the profiles. The durable servers take ten times as
// long as the others, because they wait for the disk.
var rotation = []*Profile{ordinary, tight, rated, ordinary, tight, durable, ordinary, tight, rated, ordinary}

// blockSize is how many seeds in a row have the same profile. They share a pair of servers.
const blockSize = 20

// SequenceOf returns the sequence of a seed, with the profile that belongs to it.
func SequenceOf(seed uint64) *Sequence {
	return Generate(seed, rotation[seed/blockSize%uint64(len(rotation))])
}

// tries is how often a run is done again that the change of a second has torn apart.
const tries = 8

// confirmations is how often the shortest sequence runs until it shows the difference again,
// spread over a second: a server that rounds a time shows it only in one half of each.
const confirmations = 6

// Searcher runs sequences, and takes a new pair of servers when the old one is worn.
type Searcher struct {
	tb   testing.TB
	pair *Pair
	// Shrinking is how long it may look for a shorter sequence.
	Shrinking time.Duration
	// reports is the directory for the files about differences.
	reports string
	// wrong are settings that only the server under test gets. They are for the test of
	// this package, which needs a server that is different.
	wrong map[string]string
}

// NewSearcher returns a searcher that has no servers yet.
func NewSearcher(tb testing.TB) *Searcher {
	tb.Helper()
	return &Searcher{tb: tb, Shrinking: time.Minute, reports: os.Getenv(ReportsVariable)}
}

// Run runs a sequence until a run counts. An outcome that is still torn says that the
// machine is too slow to compare anything.
func (s *Searcher) Run(ctx context.Context, sequence *Sequence) *Outcome {
	s.tb.Helper()
	outcome, err := s.try(ctx, sequence)
	if err != nil {
		s.tb.Fatalf("seed %d (%s): %v\n%s", sequence.Seed, sequence.Profile, err, s.kept(sequence, outcome))
	}
	return outcome
}

func (s *Searcher) try(ctx context.Context, sequence *Sequence) (outcome *Outcome, err error) {
	s.tb.Helper()
	for range tries {
		if err := within(os.TempDir(), roomForRun); err != nil {
			return nil, err
		}
		if s.pair == nil || s.pair.profile.Name != sequence.Profile || s.pair.Worn() {
			s.Close()
			profile := ProfileNamed(sequence.Profile)
			if profile == nil {
				return nil, fmt.Errorf("there is no profile %q", sequence.Profile)
			}
			s.pair = newPair(s.tb, profile, s.wrong)
		}
		if outcome, err = s.pair.Run(ctx, sequence); err != nil || !outcome.Torn {
			break
		}
	}
	return outcome, err
}

// kept says where everything about a run is that was the last one of its servers.
func (s *Searcher) kept(sequence *Sequence, outcome *Outcome) string {
	if outcome == nil {
		return "there was no run"
	}
	path, err := s.keep(sequence, outcome)
	if err != nil {
		return fmt.Sprintf("no file has the run: %v", err)
	}
	return "the steps, both stores and both logs are in " + path
}

// Close ends the servers.
func (s *Searcher) Close() {
	if s.pair != nil {
		s.pair.Close()
		s.pair = nil
	}
}

// Explain looks for the shortest sequence that shows a difference, and writes a report
// about it.
func (s *Searcher) Explain(ctx context.Context, sequence *Sequence, outcome *Outcome) string {
	s.tb.Helper()
	s.tb.Logf("seed %d (%s) shows a difference, and a shorter sequence is looked for: %s\n%s\n%s",
		sequence.Seed, sequence.Profile, outcome.Class, strings.Join(outcome.Found, "\n"), s.kept(sequence, outcome))
	runs := 0
	with := func(ops []Op) *Outcome {
		runs++
		found, err := s.try(ctx, &Sequence{Seed: sequence.Seed, Profile: sequence.Profile, Ops: ops})
		if err != nil {
			// Without some step the servers do not come to rest, for example.
			return &Outcome{}
		}
		return found
	}
	shards := ProfileNamed(sequence.Profile).shards
	small := &shrinker{until: time.Now().Add(s.Shrinking), fails: func(ops []Op) bool {
		// Without its ID a task goes to a random shard, and then it depends on that whether the
		// servers differ.
		if shards > 1 && slices.ContainsFunc(ops, func(op Op) bool { return leftToChance(&op) }) {
			return false
		}
		return with(ops).Class == outcome.Class
	}}
	short := &Sequence{Seed: sequence.Seed, Profile: sequence.Profile, Ops: small.shrink(sequence.Ops, outcome)}
	last := with(short.Ops)
	for more := 1; last.Class != outcome.Class && more < confirmations; more++ {
		time.Sleep(time.Second / confirmations)
		last = with(short.Ops)
	}
	if last.Class != outcome.Class {
		return fmt.Sprintf("The servers differ: %s\n%s\n\n%d more runs do not show it, so chance has a part in it. The whole run was:\n%s",
			outcome.Class, strings.Join(outcome.Found, "\n"), confirmations, strings.Join(outcome.Trace, "\n"))
	}
	count := SequencesVariable
	switch sequence.Profile {
	case timed.Name, expiring.Name:
		count = TimedVariable
	case halves.Name, quarters.Name:
		count = ShardedVariable
	case streamed.Name, streamedHalves.Name:
		count = StreamedVariable
	}
	return fmt.Sprintf(`The servers differ: %s

%s

%d of %d steps are left after %d runs. What they were:

%s

To run them again, write these lines into a file and name it in %s:

%s
To run the whole sequence again: %s=%d %s=1`,
		last.Class, strings.Join(last.Found, "\n"), len(short.Ops), len(sequence.Ops), runs, strings.Join(last.Trace, "\n"),
		ReplayVariable, short.JSON(), SeedVariable, sequence.Seed, count)
}
