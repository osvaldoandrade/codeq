package differential

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

// keep writes all that is known about a run into a file, and returns its path. It has to come
// before the next run: a difference that chance has a part in may not come back, and nobody
// could say then what it was.
func (s *Searcher) keep(sequence *Sequence, outcome *Outcome) (path string, err error) {
	dir := fromRoot(s.reports)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, fmt.Sprintf("seed-%d-%s-*.txt", sequence.Seed, sequence.Profile))
	if err != nil {
		return "", err
	}
	s.pair.record(file, sequence, outcome)
	return file.Name(), file.Close()
}

// record writes a run as text. The sequence comes first, so that TestReplay can read the file.
func (p *Pair) record(w io.Writer, sequence *Sequence, outcome *Outcome) {
	section := func(name, text string) { _, _ = fmt.Fprintf(w, "\n==== %s\n\n%s\n", name, text) }
	_, _ = io.WriteString(w, sequence.JSON())
	section("what was found at "+time.Now().Format(time.RFC3339Nano), outcome.Class+"\n\n"+strings.Join(outcome.Found, "\n"))
	// What an earlier run has left in the stores can still change.
	section("the runs of these servers, the last one is this", strings.Join(p.ran, "\n"))
	section("the steps", strings.Join(outcome.Trace, "\n"))
	token, err := p.issuer.token(operator, "", time.Now())
	if err != nil {
		section("no backup", err.Error())
		return
	}
	for _, s := range sides {
		now, err := p.servers[s].dump(token)
		if err != nil {
			section(fmt.Sprintf("the server %v has no store to show", s), err.Error())
			continue
		}
		section(fmt.Sprintf("the store of the server %v, with a * where the run has changed it", s), strings.Join(now.lines(outcome.before[s]), "\n"))
	}
	for _, s := range sides {
		section(fmt.Sprintf("the log of the server %v", s), p.servers[s].log.String())
	}
}

// lines returns the entries of a store in the order of their keys, and those that are gone.
func (d dump) lines(before dump) []string {
	changed := map[string]bool{}
	all := d.since(nil)
	for _, e := range d.since(before) {
		changed[e.key.String()] = true
		if e.gone {
			all = append(all, e)
		}
	}
	lines := make([]string, 0, len(all))
	for _, e := range all {
		mark, value := "  ", " = "+printable(e.value)
		if changed[e.key.String()] {
			mark = "* "
		}
		if e.gone {
			value = " is gone"
		}
		lines = append(lines, mark+e.key.String()+value)
	}
	slices.SortFunc(lines, func(a, b string) int { return strings.Compare(a[2:], b[2:]) })
	return lines
}
