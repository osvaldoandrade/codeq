package differential

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// pairs is how many pairs of servers work at the same time.
const pairs = 2

// TestSequences runs sequences in which nothing happens by itself: those of the seeds from
// SeedVariable on, as many as SequencesVariable says. Like the other tests it runs one block
// of seeds for each of its settings by default, except for the durable servers, which would
// take most of the time.
func TestSequences(t *testing.T) {
	compare(t, number(t, SequencesVariable, 3*blockSize), SequenceOf, time.Minute)
}

// TestTimed runs sequences in which time passes, as many as TimedVariable says. Each of them
// takes twenty seconds, and has all the scenes of generate_timed.go.
func TestTimed(t *testing.T) {
	compare(t, number(t, TimedVariable, 2), GenerateTimed, 5*time.Minute)
}

// TestShards runs sequences on servers with two and with four shards, as many as
// ShardedVariable says.
func TestShards(t *testing.T) {
	compare(t, number(t, ShardedVariable, 2*blockSize), generateSharded, time.Minute)
}

// TestStreams runs sequences whose producers and workers use the gRPC streams, as many as
// StreamedVariable says.
func TestStreams(t *testing.T) {
	compare(t, number(t, StreamedVariable, 2*blockSize), generateStreamed, time.Minute)
}

// compare runs the sequences of some seeds on a few pairs of servers.
func compare(t *testing.T, count uint64, sequenceOf func(seed uint64) *Sequence, shrinking time.Duration) {
	t.Helper()
	first := number(t, SeedVariable, 0)
	work := &seeds{next: first, end: first + count, failures: int(number(t, FailuresVariable, 1)), classes: map[string]bool{}, sequenceOf: sequenceOf}
	start := time.Now()
	t.Cleanup(func() {
		took := time.Since(start)
		t.Logf("%d sequences with %d steps in %s: %.1f sequences in a second. %d could not be compared, with the seeds %d",
			work.done, work.steps, took.Round(time.Millisecond), float64(work.done)/took.Seconds(), len(work.torn), work.torn)
		if ProfileNamed(sequenceOf(first).Profile).streams {
			t.Logf("%d steps went over a stream", work.streamed)
			if work.streamed == 0 && work.done > 0 {
				t.Error("no step has gone over a stream")
			}
		}
		if len(work.torn) > max(1, work.done/20) {
			t.Errorf("this machine is too busy: %d of %d sequences took too long in each of %d runs", len(work.torn), work.done, tries)
		}
	})
	for range pairs {
		t.Run("pair", func(t *testing.T) {
			t.Parallel()
			searcher := NewSearcher(t)
			searcher.Shrinking = shrinking
			for block := work.block(); len(block) > 0; block = work.block() {
				for _, sequence := range block {
					if !work.enough() {
						work.run(t, searcher, sequence)
					}
				}
			}
		})
	}
}

// run runs a sequence, and explains a difference if it is of a new kind.
func (s *seeds) run(t *testing.T, searcher *Searcher, sequence *Sequence) {
	t.Helper()
	outcome := searcher.Run(t.Context(), sequence)
	for what := range outcome.Answers {
		if strings.Contains(what, " 500 ") { // the same from both servers, and still wrong
			t.Logf("seed %d: the reference answers %s", sequence.Seed, what)
		}
	}
	if s.count(sequence, outcome) {
		t.Errorf("seed %d, profile %s. %s", sequence.Seed, sequence.Profile, searcher.Explain(t.Context(), sequence, outcome))
	}
}

// seeds hands out the work, and counts what has been done.
type seeds struct {
	sequenceOf func(seed uint64) *Sequence
	// mu guards what is below.
	mu        sync.Mutex
	next, end uint64
	done      int
	steps     int
	streamed  int
	// torn are the seeds of the sequences that could not be compared. One that comes back in
	// every run is a mistake in its sequence, and not a busy machine.
	torn []uint64
	// failures is how many kinds of differences are shown, and classes has those.
	failures int
	classes  map[string]bool
}

// block returns the next sequences that share a profile, and with that a pair of servers.
func (s *seeds) block() []*Sequence {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []*Sequence
	for s.next < s.end && len(all) < blockSize {
		next := s.sequenceOf(s.next)
		if len(all) > 0 && next.Profile != all[0].Profile {
			break
		}
		all = append(all, next)
		s.next++
	}
	return all
}

func (s *seeds) enough() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.classes) >= s.failures
}

// count takes an outcome in, and reports whether it has a difference of a new kind.
func (s *seeds) count(sequence *Sequence, outcome *Outcome) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done++
	s.steps += len(sequence.Ops)
	s.streamed += outcome.Streamed
	if outcome.Torn {
		s.torn = append(s.torn, sequence.Seed)
	}
	if outcome.Torn || outcome.OK() || s.classes[outcome.Class] || len(s.classes) >= s.failures {
		return false
	}
	s.classes[outcome.Class] = true
	return true
}

func number(t *testing.T, variable string, otherwise uint64) uint64 {
	t.Helper()
	text := os.Getenv(variable)
	if text == "" {
		return otherwise
	}
	n, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		t.Fatalf("%s: %v", variable, err)
	}
	return n
}

// TestADifferenceIsFoundAndExplained gives the server under test another pause before a
// retry. A short sequence has to show that, and it has to show it again after it was stored.
// The file about the first run has to be there as well.
func TestADifferenceIsFoundAndExplained(t *testing.T) {
	searcher := NewSearcher(t)
	searcher.reports = t.TempDir()
	searcher.wrong = map[string]string{backoffBase: "101"}
	for seed := range uint64(blockSize) {
		sequence := SequenceOf(seed)
		outcome := searcher.Run(t.Context(), sequence)
		if outcome.OK() {
			continue
		}
		report := searcher.Explain(t.Context(), sequence, outcome)
		_, stored, _ := strings.Cut(report, ReplayVariable+":\n")
		stored, _, _ = strings.Cut(stored, "To run the whole")
		short, err := Read(strings.NewReader(stored))
		if err != nil {
			t.Fatalf("%v\n%s", err, report)
		}
		if again := searcher.Run(t.Context(), short); again.Class != outcome.Class || len(short.Ops) > 4 || !strings.Contains(report, "/nack") {
			t.Errorf("the sequence of the report ends with %q and not with %q:\n%s", again.Class, outcome.Class, report)
		}
		checkRecord(t, searcher.reports, sequence)
		return
	}
	t.Errorf("%d sequences have not found the other pause", blockSize)
}

// checkRecord reads the only file about a difference. It begins with the whole sequence, and
// has the store of each server with what the run has changed.
func checkRecord(t *testing.T, dir string, sequence *Sequence) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the files about one difference are %q, %v", files, err)
	}
	text, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	stored, err := Read(bytes.NewReader(text))
	if err != nil || stored.JSON() != sequence.JSON() {
		t.Errorf("the file has another sequence, or none: %v", err)
	}
	for _, s := range sides {
		_, store, _ := strings.Cut(string(text), fmt.Sprintf("==== the store of the server %v,", s))
		store, _, _ = strings.Cut(store, "\n====")
		if !strings.Contains(store, "\n* tasks ") {
			t.Errorf("the file has no task that the server %v has changed:\n%s", s, store)
		}
	}
}

// TestAServerThatEndsByItselfIsAMistake ends one behind the back of its pair. Without an
// error the pair would only be replaced, and nobody would hear of a crash.
func TestAServerThatEndsByItselfIsAMistake(t *testing.T) {
	p := newPair(t, ordinary, nil)
	if err := p.servers[judge].process.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if !p.servers[judge].ends() || !p.Worn() {
		t.Error("the pair does not see that a server has ended")
	}
	failures := p.stop()
	if failures[judge] == nil || !strings.Contains(failures[judge].Error(), "has ended by itself") || failures[candidate] != nil {
		t.Errorf("the failures are %v", failures)
	}
}

// TestReplay runs the sequence in the file that ReplayVariable names, and shows every
// request and answer.
func TestReplay(t *testing.T) {
	path := os.Getenv(ReplayVariable)
	if path == "" {
		t.Skip(ReplayVariable + " names no sequence to run")
	}
	file, err := os.Open(fromRoot(path))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	sequence, err := Read(file)
	if err != nil {
		t.Fatal(err)
	}
	outcome := NewSearcher(t).Run(t.Context(), sequence)
	t.Logf("the steps:\n%s", strings.Join(outcome.Trace, "\n"))
	if !outcome.OK() {
		t.Errorf("the servers differ: %s\n%s", outcome.Class, strings.Join(outcome.Found, "\n"))
	}
}
