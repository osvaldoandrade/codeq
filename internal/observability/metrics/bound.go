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
// digit, and so does the name of a topic.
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

// commands bounds the command label of every metric of this process, and topics
// the topic label.
var (
	commands = newBound(commandLabel)
	topics   = newBound(topicLabel)
)

// SetMaxSeries sets how many commands have series of their own, and how many
// topics. The metrics belong to the process, so the bound does too: the last server
// that starts in it decides. Before the first one there is no bound.
func SetMaxSeries(n int) {
	commands.max.Store(int64(n))
	topics.max.Store(int64(n))
}

// Command returns the value of the command label for cmd, or Other. Clients make up
// commands, so no metric takes one without asking here.
//
// The label is the command as it is spelled. A queue is the same in whatever case
// clients write its command, so all of them have one label: the spelling that the
// process met first.
func Command(cmd domain.Command) string { return commands.label(string(cmd)) }

// Topic returns the value of the topic label for the topic with the name, or Other.
// The tenants make up topics, and those of two tenants with one name count together.
func Topic(name string) string { return topics.label(name) }

// CommandOf is Command for the name of a queue in the keys of the store, which is in
// lower case. It returns false for a command that the process has not met. It does
// not take the name for the spelling, because the next client may have another one.
func CommandOf(name string) (label string, known bool) {
	if label, ok := commands.labelOf(name); ok || !commands.full() {
		return label, ok
	}
	return Other, true
}

// bound keeps the number of series of a label finite whose values clients make
// up. The first max values stand for themselves and all later ones for Other.
// Nobody loses a place again, so a series means the same as long as the process
// runs. Values that differ only in case are one.
//
// A lookup takes no lock, and it allocates nothing for the first spelling of a
// value.
type bound struct {
	max    atomic.Int64
	folded prometheus.Counter

	// labels has the label of every value with a place under the value in lower
	// case, and spelled under its first spelling.
	labels, spelled sync.Map
	// size is how many labels there are. adding guards all of it against two new
	// values at once.
	size   atomic.Int64
	adding sync.Mutex
}

func newBound(label string) *bound {
	b := &bound{folded: FoldedTotal.WithLabelValues(label)}
	b.max.Store(math.MaxInt64)
	return b
}

func (b *bound) label(value string) string {
	if label, ok := b.spelled.Load(value); ok {
		return label.(string)
	}
	name := strings.ToLower(value)
	if label, ok := b.labelOf(name); ok {
		return label
	}
	if label, ok := b.add(name, value); ok {
		return label
	}
	b.folded.Inc()
	return Other
}

// labelOf returns the label of the value that is name in lower case, if it has one.
func (b *bound) labelOf(name string) (string, bool) {
	if label, ok := b.labels.Load(name); ok {
		return label.(string), true
	}
	return "", false
}

func (b *bound) full() bool { return b.size.Load() >= b.max.Load() }

// add gives value, which is name in lower case, a place and returns its label. It
// returns false when there is no place left.
func (b *bound) add(name, value string) (string, bool) {
	if b.full() {
		return "", false
	}
	b.adding.Lock()
	defer b.adding.Unlock()
	if label, ok := b.labelOf(name); ok || b.full() {
		return label, ok
	}
	// Both can be a piece of a decoded task, which the maps would keep in memory
	// with its payload.
	name, value = strings.Clone(name), strings.Clone(value)
	label := validLabel(value)
	b.labels.Store(name, label)
	b.spelled.Store(value, label)
	b.size.Add(1)
	return label, true
}

// validLabel returns value as a label can have it. The client library panics over
// one that is no UTF-8.
func validLabel(value string) string { return strings.ToValidUTF8(value, "\uFFFD") }

// all returns every label in use, without Other.
func (b *bound) all() []string {
	var labels []string
	b.labels.Range(func(_, label any) bool {
		labels = append(labels, label.(string))
		return true
	})
	return labels
}
