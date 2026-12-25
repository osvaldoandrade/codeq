package metrics

import (
	"strconv"
	"sync"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func testBound(label string, limit int64) *bound {
	b := newBound(label)
	b.max.Store(limit)
	return b
}

func TestTheFirstValuesOfABoundedLabelKeepTheirSeries(t *testing.T) {
	t.Parallel()
	const name = "in_order"
	b := testBound(name, 2)
	for _, step := range []struct{ value, want string }{
		{"a", "a"}, {"b", "b"}, {"c", Other}, {"a", "a"}, {"", Other}, {"b", "b"}, {"c", Other},
	} {
		if got := b.label(step.value); got != step.want {
			t.Fatalf("%q counts under %q, want %q", step.value, got, step.want)
		}
	}
	if folded := metric.Process(t).Total("codeq_metrics_folded_total", map[string]string{"label": name}); folded != 3 {
		t.Errorf("%v values were folded, want 3", folded)
	}

	// A server with a higher bound makes room for more.
	b.max.Store(3)
	if got := b.label("c"); got != "c" {
		t.Errorf("with a place left, c counts under %q", got)
	}
	// With a lower one nobody loses a series that has counted already.
	b.max.Store(1)
	if a, d := b.label("a"), b.label("d"); a != "a" || d != Other {
		t.Errorf("with a lower bound, a counts under %q and d under %q", a, d)
	}
}

// Whoever comes first gets the last places, and all callers see the same.
func TestABoundHoldsUnderConcurrentUse(t *testing.T) {
	t.Parallel()
	const limit, values = 10, 200
	b := testBound("at_once", limit)
	labels := make([][]string, 8)
	var wg sync.WaitGroup
	for i := range labels {
		wg.Go(func() {
			for v := range values {
				labels[i] = append(labels[i], b.label(strconv.Itoa(v)))
			}
		})
	}
	wg.Wait()
	kept := map[string]bool{}
	for v := range values {
		settled := b.label(strconv.Itoa(v))
		kept[settled] = true
		for i := range labels {
			if labels[i][v] != settled {
				t.Fatalf("value %d is %q for one caller and %q for another", v, labels[i][v], settled)
			}
		}
	}
	if len(kept) != limit+1 {
		t.Fatalf("%d labels for a bound of %d: %v", len(kept), limit, kept)
	}
}

// Every create, claim and result asks for the label of its command.
func TestAKnownCommandCostsNoAllocation(t *testing.T) {
	cmd := domain.Command("KNOWN_" + strconv.Itoa(7))
	Command(cmd)
	if n := testing.AllocsPerRun(100, func() { Command(cmd) }); n != 0 {
		t.Errorf("%v allocations for a known command", n)
	}
}

func BenchmarkCommand(b *testing.B) {
	cmds := make([]domain.Command, 50)
	for i := range cmds {
		cmds[i] = domain.Command("GENERATE_REPORT_" + strconv.Itoa(i))
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			Command(cmds[i%len(cmds)])
		}
	})
}
