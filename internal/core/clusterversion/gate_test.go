package clusterversion

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// future stands for a feature of a version this build does not have yet.
var future = Feature{name: "future", since: 9, below: "nothing happens"}

func TestGateTurnsAFeatureOnAtItsVersion(t *testing.T) {
	g := NewGate()
	if g.Version() != Min || g.Enabled(TopicCatalog) || g.Enabled(future) {
		t.Fatalf("a new gate is at %d with topic-catalog %t; want %d and nothing on", g.Version(), g.Enabled(TopicCatalog), Min)
	}
	if from := g.Raise(8); from != Min {
		t.Fatalf("Raise(8) came from %d, want %d", from, Min)
	}
	if !g.Enabled(TopicCatalog) || !g.Enabled(ScheduleCatalog) || g.Enabled(future) {
		t.Fatal("at version 8 the features of version 1 are on and the one of version 9 is not")
	}
	g.Raise(9)
	if !g.Enabled(future) || g.Require(future) != nil {
		t.Fatal("the feature of version 9 is off at version 9")
	}
}

// A restarted node replays its log and sees the versions it has been through.
func TestGateNeverFalls(t *testing.T) {
	g := NewGate()
	g.Raise(5)
	for _, old := range []Version{3, 5, 0} {
		if from := g.Raise(old); from != 5 || g.Version() != 5 {
			t.Fatalf("Raise(%d) at version 5 returned %d and left the gate at %d", old, from, g.Version())
		}
	}
}

func TestGateEarlyFeaturesDoNotWaitForTheVersion(t *testing.T) {
	g := NewGate(TopicCatalog)
	if !g.Enabled(TopicCatalog) || g.Enabled(ScheduleCatalog) {
		t.Fatal("want topic-catalog on and schedule-catalog off at version 0")
	}
	g.Raise(1)
	if !g.Enabled(TopicCatalog) || !g.Enabled(ScheduleCatalog) {
		t.Fatal("want both on at version 1")
	}
}

func TestRequireNamesTheFeatureAndBothVersions(t *testing.T) {
	g := NewGate()
	g.Raise(3)
	err := g.Require(future)
	var disabled *DisabledError
	if !errors.As(err, &disabled) || disabled.Feature != future || disabled.Cluster != 3 {
		t.Fatalf("Require(future) = %v, want a DisabledError at version 3", err)
	}
	for _, want := range []string{"future", "version 9", "is at 3", "raft.maxClusterVersion", "docs/upgrading.md"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message does not mention %q: %s", want, err)
		}
	}
	// Any route that returns the error answers 503 feature_unavailable with
	// this message.
	if answer := domain.AsError(err); !errors.Is(err, domain.ErrFeatureUnavailable) || answer.Message != err.Error() {
		t.Errorf("a client is told %+v", answer)
	}
	if g.Require(TopicCatalog) != nil {
		t.Error("a feature that is on is required without an error")
	}
}

// Every write path of later features asks the gate, so asking must not
// allocate, whatever the answer is.
func TestEnabledDoesNotAllocate(t *testing.T) {
	on, off := NewGate(), NewGate()
	on.Raise(1)
	if n := testing.AllocsPerRun(1000, func() { _, _ = on.Enabled(TopicCatalog), off.Enabled(TopicCatalog) }); n != 0 {
		t.Fatalf("Enabled allocates %.0f times", n)
	}
}

func TestGateIsSafeForConcurrentUse(t *testing.T) {
	g := NewGate()
	var wg sync.WaitGroup
	for v := range Version(8) {
		wg.Go(func() {
			for range 200 {
				g.Raise(v)
				if g.Version() < v {
					t.Errorf("the gate is at %d after Raise(%d)", g.Version(), v)
					return
				}
			}
		})
	}
	wg.Wait()
	if g.Version() != 7 {
		t.Fatalf("the gate ended at %d, want the highest version raised, 7", g.Version())
	}
}

func BenchmarkEnabled(b *testing.B) {
	g := NewGate()
	g.Raise(1)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if !g.Enabled(TopicCatalog) {
				b.Error("off")
			}
		}
	})
}
