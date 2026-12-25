package metrics

import (
	"math"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Other is the label value of everything beyond metrics.maxSeries. No client can
// create a task with this command, because a command starts with a letter or a
// digit.
const Other = "_other"

// FoldedTotal counts the values that went into the series of Other. label is
// the label they belong to.
var FoldedTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "metrics_folded_total",
		Help:      "Values counted under _other because metrics.maxSeries others have series of their own, by the label they belong to.",
	},
	[]string{"label"},
)

func init() { prometheus.MustRegister(FoldedTotal) }

// commands bounds the command label of every metric of this process.
var commands = newBound(commandLabel)

// SetMaxSeries sets how many commands have series of their own. The metrics
// belong to the process, so the bound does too: the last server that starts in
// it decides. Before the first one there is no bound.
func SetMaxSeries(n int) { commands.max.Store(int64(n)) }

// Command returns the value of the command label for cmd: the command as it is
// spelled, or Other. Clients make up commands, so no metric takes one without
// asking here.
func Command(cmd domain.Command) string { return commands.label(string(cmd)) }

// bound keeps the number of series of a label finite whose values clients make
// up. The first max values stand for themselves and all later ones for Other.
// Nobody loses a place again, so a series means the same as long as the process
// runs.
//
// A lookup takes no lock and allocates nothing unless the value is new.
type bound struct {
	max    atomic.Int64
	folded prometheus.Counter

	known sync.Map // the values with a place, each with its label
	// size is how many there are. adding guards both against two new values at
	// once.
	size   atomic.Int64
	adding sync.Mutex
}

func newBound(label string) *bound {
	b := &bound{folded: FoldedTotal.WithLabelValues(label)}
	b.max.Store(math.MaxInt64)
	return b
}

func (b *bound) label(value string) string {
	if label, ok := b.known.Load(value); ok {
		return label.(string)
	}
	if b.size.Load() < b.max.Load() {
		b.add(value)
	}
	// Somebody else may have given the last place to the same value.
	if label, ok := b.known.Load(value); ok {
		return label.(string)
	}
	b.folded.Inc()
	return Other
}

// add gives value a place, if there is one left.
func (b *bound) add(value string) {
	b.adding.Lock()
	defer b.adding.Unlock()
	if b.size.Load() >= b.max.Load() {
		return
	}
	// value can be a piece of a decoded task, which the label would keep in
	// memory with its payload.
	value = strings.Clone(value)
	if _, there := b.known.LoadOrStore(value, value); !there {
		b.size.Add(1)
	}
}
