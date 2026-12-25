package queuetopic

import (
	"slices"
	"testing"
)

func TestNotYetEnforcedNamesWhatWillChange(t *testing.T) {
	every := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	quiet := Policy{PriorityTiers: every, MaxAttempts: 5, DeadLetterTopicRef: "events-dlq"}
	with := func(change func(*Policy)) Policy {
		p := quiet
		change(&p)
		return p
	}
	for name, tc := range map[string]struct {
		policy     Policy
		deadLetter bool
		want       []string
	}{
		"nothing changes":                           {quiet, false, nil},
		"fewer priorities":                          {with(func(p *Policy) { p.PriorityTiers = []int{1, 3} }), false, []string{fieldPriorityTiers}},
		"ten is not a priority of a task":           {with(func(p *Policy) { p.PriorityTiers = []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10} }), false, []string{fieldPriorityTiers}},
		"other attempts than the server's":          {with(func(p *Policy) { p.MaxAttempts = 10 }), false, []string{fieldMaxAttempts}},
		"the dead-letter topic exists":              {quiet, true, []string{fieldDeadLetter}},
		"absolute expiry is not dead-letter routed": {with(func(p *Policy) { p.AbsoluteExpiry = true }), true, nil},
		"retention":                             {with(func(p *Policy) { p.RetentionSeconds = 60 }), false, []string{fieldRetention}},
		"retention applied by absolute expiry":  {with(func(p *Policy) { p.RetentionSeconds, p.AbsoluteExpiry = 60, true }), false, nil},
		"consumers":                             {with(func(p *Policy) { p.MaxConsumers = 3 }), false, []string{fieldMaxConsumers}},
		"every field, in the order of the type": {Policy{PriorityTiers: []int{1}, MaxAttempts: 1, DeadLetterTopicRef: "d", RetentionSeconds: 1, MaxConsumers: 1}, true, []string{fieldPriorityTiers, fieldMaxAttempts, fieldDeadLetter, fieldRetention, fieldMaxConsumers}},
	} {
		if got := (Topic{Policy: tc.policy}).NotYetEnforced(5, tc.deadLetter); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
