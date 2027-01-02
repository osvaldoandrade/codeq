package differential

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

// shrinker makes a failing sequence smaller, as long as it fails in the same way.
type shrinker struct {
	// fails runs a sequence and reports whether it still shows the difference.
	fails func(ops []Op) bool
	// until is when it has to be content with what it has.
	until time.Time
}

// shrink takes steps away, and then parts of the steps that are left, until nothing more
// can go. Every step is needed for the difference after that, unless the time was up.
func (s *shrinker) shrink(ops []Op, outcome *Outcome) []Op {
	if outcome.At > 0 {
		last := slices.IndexFunc(ops, func(op Op) bool { return op.N == outcome.At })
		ops = s.better(ops, ops[:last+1])
	}
	if name := sceneName.FindString(suspect(ops, outcome)); name != "" {
		ops = s.better(ops, slices.DeleteFunc(slices.Clone(ops), func(op Op) bool {
			other := sceneName.FindString(op.Path + op.Body)
			return other != "" && other != name
		}))
	}
	// A reference that counts through a list means another task when a step is taken away
	// that added to the list. So it becomes one to the answer that had the task.
	ops = s.better(ops, pin(ops, outcome.pinned))
	for before := -1; before != size(ops) && time.Now().Before(s.until); {
		before = size(ops)
		ops = s.simpler(s.fewer(ops))
	}
	return ops
}

// sceneName is the name of a scene of generate_timed.go. The steps of the others are the
// first that can go, and there is no time to find that out one by one.
var sceneName = regexp.MustCompile(`\bs\d+\b`)

// suspect returns the text in which the name of the scene that failed should be.
func suspect(ops []Op, outcome *Outcome) string {
	if at := slices.IndexFunc(ops, func(op Op) bool { return op.N == outcome.At }); outcome.At > 0 && at >= 0 {
		return ops[at].Path + ops[at].Body
	}
	return strings.Join(outcome.Found, "\n")
}

// better returns the second sequence if it fails too, and the first one if it does not.
func (s *shrinker) better(ops, smaller []Op) []Op {
	if time.Now().Before(s.until) && s.fails(smaller) {
		return smaller
	}
	return ops
}

func pin(ops []Op, pinned map[int]map[string]string) []Op {
	fixed := slices.Clone(ops)
	for i := range fixed {
		for from, to := range pinned[fixed[i].N] {
			fixed[i].Path = strings.ReplaceAll(fixed[i].Path, from, to)
			fixed[i].Body = strings.ReplaceAll(fixed[i].Body, from, to)
		}
	}
	return fixed
}

func size(ops []Op) int {
	total := 0
	for i := range ops {
		total += 1 + len(ops[i].Path) + len(ops[i].Body) + len(ops[i].Header)
	}
	return total
}

// fewer takes away runs of steps, long ones first.
func (s *shrinker) fewer(ops []Op) []Op {
	for length := (len(ops) + 1) / 2; length > 0; length /= 2 {
		for at := len(ops) - length; at > -length; at -= length {
			from := max(at, 0)
			if from >= len(ops) {
				continue
			}
			rest := slices.Concat(ops[:from], ops[min(from+length, len(ops)):])
			ops = s.better(ops, rest)
		}
	}
	return ops
}

// simpler takes parts out of the steps.
func (s *shrinker) simpler(ops []Op) []Op {
	for i := range ops {
		for again := true; again; {
			again = false
			for _, op := range parts(&ops[i]) {
				changed := slices.Clone(ops)
				changed[i] = op
				if time.Now().Before(s.until) && s.fails(changed) {
					ops, again = changed, true
					break
				}
			}
		}
	}
	return ops
}

// parts returns what a step becomes when one thing is missing in it.
func parts(op *Op) []Op {
	var all []Op
	for name := range op.Header {
		one := *op
		one.Header = map[string]string{}
		for other, value := range op.Header {
			if other != name {
				one.Header[other] = value
			}
		}
		all = append(all, one)
	}
	if path, query, has := strings.Cut(op.Path, "?"); has {
		params := strings.Split(query, "&")
		for i := range params {
			one := *op
			one.Path = strings.TrimSuffix(path+"?"+strings.Join(slices.Delete(slices.Clone(params), i, i+1), "&"), "?")
			all = append(all, one)
		}
	}
	for _, body := range less(op.Body) {
		one := *op
		one.Body = body
		all = append(all, one)
	}
	return all
}

// less returns the JSON texts that have one member less than this one, at any depth. A
// text that is no compact JSON has none.
func less(text string) []string {
	var all []string
	for _, form := range []struct {
		open, close string
	}{{"{", "}"}, {"[", "]"}} {
		members := split(text, json.Delim(form.open[0]))
		for i := range members {
			all = append(all, form.open+strings.Join(slices.Delete(slices.Clone(members), i, i+1), ",")+form.close)
		}
		for i, member := range members {
			name, own := "", member
			if form.open == "{" {
				name, own = cutMember(member)
				name += ":"
			}
			for _, smaller := range less(own) {
				changed := slices.Clone(members)
				changed[i] = name + smaller
				all = append(all, form.open+strings.Join(changed, ",")+form.close)
			}
		}
	}
	return all
}
