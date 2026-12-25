package metrics

import (
	"math"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func testBound(label string, limit int64) *bound {
	b := newBound(label)
	b.max.Store(limit)
	return b
}

// folded is how often a value of a label had to count under Other.
func folded(t *testing.T, label string) float64 {
	t.Helper()
	return metric.Process(t).Total("codeq_metrics_folded_total", map[string]string{"label": label})
}

func TestTheFirstValuesOfABoundedLabelKeepTheirSeries(t *testing.T) {
	t.Parallel()
	const name = "in_order"
	b, before := testBound(name, 2), folded(t, name)
	for _, step := range []struct{ value, want string }{
		{"a", "a"}, {"b", "b"}, {"c", Other}, {"a", "a"}, {"", Other}, {"b", "b"}, {"c", Other},
	} {
		if got := b.label(step.value); got != step.want {
			t.Fatalf("%q counts under %q, want %q", step.value, got, step.want)
		}
	}
	if n := folded(t, name) - before; n != 3 {
		t.Errorf("%v values were folded, want 3", n)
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

// The store knows a command in lower case only, and clients may differ in how they
// write it. All of it is one queue and has one label, which takes one place.
func TestTheSpellingsOfAValueHaveOneLabel(t *testing.T) {
	t.Parallel()
	b := testBound("spellings", 2)
	if _, known := b.labelOf("render"); known {
		t.Error("a value has a label that nobody has used")
	}
	for _, step := range []struct{ value, want string }{
		{"Render", "Render"}, {"render", "Render"}, {"RENDER", "Render"}, {"scan", "scan"}, {"Scan", "scan"}, {"mail", Other}, {"rendeR", "Render"},
	} {
		if got := b.label(step.value); got != step.want {
			t.Errorf("%q counts under %q, want %q", step.value, got, step.want)
		}
	}
	if label, known := b.labelOf("render"); label != "Render" || !known {
		t.Errorf("the queue render has the label %q, %v", label, known)
	}
	if labels := slices.Sorted(slices.Values(b.all())); !slices.Equal(labels, []string{"Render", "scan"}) {
		t.Errorf("the labels are %q", labels)
	}
}

// Before v0.6.0 a command could be anything. The client library panics over a label
// that is no UTF-8.
func TestALabelIsUTF8(t *testing.T) {
	t.Parallel()
	b := testBound("bytes", 5)
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "bound_test_bytes"}, []string{"bytes"})
	for range 2 {
		gauge.WithLabelValues(b.label("caf\xe9")).Inc()
	}
	if got := b.label("caf\xe9"); got != "caf\uFFFD" {
		t.Errorf("the label is %q", got)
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

// Commands and topics are bounded by one setting, and neither takes the places of
// the other. The bound of the process ends with this test.
func TestTheSettingBoundsCommandsAndTopics(t *testing.T) {
	t.Cleanup(func() { SetMaxSeries(math.MaxInt) })
	SetMaxSeries(1)
	for name, value := range map[string]func(string) string{
		commandLabel: func(cmd string) string { return Command(domain.Command(cmd)) },
		topicLabel:   Topic,
	} {
		value("first") // it takes the place, unless another test has it
		before := folded(t, name)
		if got := value("too-many"); got != Other || folded(t, name) != before+1 {
			t.Errorf("a %s beyond the bound counts under %q", name, got)
		}
	}
	if len(topics.all()) != 1 {
		t.Errorf("the topics have the labels %q", topics.all())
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
