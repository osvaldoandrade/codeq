package queuetopic

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func refusedField(err error) string {
	if refused, ok := errors.AsType[*ValidationError](err); ok {
		return refused.Field
	}
	return ""
}

func validPolicy() Policy {
	return Policy{PriorityTiers: []int{0, 3}, MaxAttempts: 5}
}

func TestNewChecksTheEnforcedFields(t *testing.T) {
	t.Parallel()
	retry := func(policy string, base, limit int) func(*Policy) {
		return func(p *Policy) { p.Retry = &Retry{Policy: policy, BaseSeconds: base, MaxSeconds: limit} }
	}
	for _, tc := range []struct {
		name   string
		change func(*Policy)
		field  string // "" when the policy is accepted
	}{
		{"no dead-letter topic", func(*Policy) {}, ""},
		{"every priority", func(p *Policy) { p.PriorityTiers = []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9} }, ""},
		{"priority 10", func(p *Policy) { p.PriorityTiers = []int{0, 10} }, testFieldPriority},
		{"negative priority", func(p *Policy) { p.PriorityTiers = []int{-1} }, testFieldPriority},
		{"retry", retry("exponential", 5, 900), ""},
		{"retry with one step", retry("fixed", 1, 1), ""},
		{"retry up to 30 days", retry("linear", 1, 2592000), ""},
		{"retry over 30 days", retry("linear", 1, 2592001), "retry.maxSeconds"},
		{"retry without a maximum", retry("linear", 1, 0), "retry.maxSeconds"},
		{"retry without a base", retry("linear", 0, 60), "retry.baseSeconds"},
		{"retry that starts over its maximum", retry("linear", 61, 60), "retry.baseSeconds"},
		{"unknown retry policy", retry("fibonacci", 1, 60), "retry.policy"},
		{"retry without a policy", retry("", 1, 60), "retry.policy"},
		{"retention of dead letters", func(p *Policy) { p.DLQRetentionSeconds = 2147483647 }, ""},
		{"negative retention of dead letters", func(p *Policy) { p.DLQRetentionSeconds = -1 }, "dlqRetentionSeconds"},
		{"too long retention of dead letters", func(p *Policy) { p.DLQRetentionSeconds = 2147483648 }, "dlqRetentionSeconds"},
		{"absolute expiry", func(p *Policy) { p.AbsoluteExpiry, p.RetentionSeconds, p.DeadLetterTopicRef = true, 60, testDeadLetter }, ""},
		{"absolute expiry with a retention of dead letters", func(p *Policy) { p.AbsoluteExpiry, p.RetentionSeconds, p.DLQRetentionSeconds = true, 60, 60 }, "dlqRetentionSeconds"},
	} {
		policy := validPolicy()
		tc.change(&policy)
		topic, err := New("acme", testEventsTopic, policy, time.Now())
		if refusedField(err) != tc.field || (err == nil) != (tc.field == "") {
			t.Errorf("%s: %v, want the field %q refused", tc.name, err, tc.field)
		}
		if err == nil && !SamePolicy(topic.Policy, policy) {
			t.Errorf("%s: stored as %+v", tc.name, topic.Policy)
		}
	}
}

func TestSamePolicySeesTheNewFields(t *testing.T) {
	t.Parallel()
	policy := validPolicy()
	policy.Retry = &Retry{Policy: "fixed", BaseSeconds: 1, MaxSeconds: 1}
	same := policy
	same.Retry = &Retry{Policy: "fixed", BaseSeconds: 1, MaxSeconds: 1}
	if !SamePolicy(policy, same) {
		t.Error("two equal retries differ")
	}
	for name, change := range map[string]func(*Policy){
		"retry":           func(p *Policy) { p.Retry = &Retry{Policy: "fixed", BaseSeconds: 1, MaxSeconds: 2} },
		"no retry":        func(p *Policy) { p.Retry = nil },
		"dead letters":    func(p *Policy) { p.DLQRetentionSeconds = 1 },
		"dead-letter ref": func(p *Policy) { p.DeadLetterTopicRef = testDeadLetter },
	} {
		other := policy
		change(&other)
		if SamePolicy(policy, other) || SamePolicy(other, policy) {
			t.Errorf("a change of %s goes unnoticed", name)
		}
	}
}

// A cluster that may still have members of the release before stores what that
// release accepts, and nothing it does not know.
func TestNewUnenforcedFollowsTheOldRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		change  func(*Policy)
		field   string
		unknown bool
	}{
		{"a policy of today", func(*Policy) {}, "", false},
		{"priority 10", func(p *Policy) { p.PriorityTiers = []int{10} }, "", false},
		{"priority 11", func(p *Policy) { p.PriorityTiers = []int{11} }, testFieldPriority, false},
		{"no attempts", func(p *Policy) { p.MaxAttempts = 0 }, testFieldMaxAttempts, false},
		{"no dead-letter topic", func(p *Policy) { p.DeadLetterTopicRef = "" }, testFieldDeadLetter, false},
		{"too many consumers", func(p *Policy) { p.MaxConsumers = 10001 }, testFieldMaxConsumer, false},
		{"a negative dispatch rate", func(p *Policy) { p.MaxDispatchPerSecond = -1 }, fieldDispatchRate, false},
		{"retry", func(p *Policy) { p.Retry = &Retry{Policy: "fixed", BaseSeconds: 1, MaxSeconds: 1} }, "", true},
		{"retention of dead letters", func(p *Policy) { p.DLQRetentionSeconds = 60 }, "", true},
	} {
		policy := validPolicy()
		policy.DeadLetterTopicRef = testDeadLetter
		tc.change(&policy)
		_, err := NewUnenforced("acme", testEventsTopic, policy, time.Now(), errors.New("a node is missing"))
		unavailable, isUnknown := errors.AsType[*UnavailableError](err)
		if refusedField(err) != tc.field || isUnknown != tc.unknown || (err == nil) != (tc.field == "" && !tc.unknown) {
			t.Errorf("%s: %v, want field %q, unknown %v", tc.name, err, tc.field, tc.unknown)
		}
		if isUnknown && !strings.Contains(unavailable.Reason, "a node is missing") {
			t.Errorf("%s: %q does not say what the cluster waits for", tc.name, unavailable.Reason)
		}
	}
}

func TestUnenforcedLeavesAbsoluteExpiryAndTheDispatchLimits(t *testing.T) {
	t.Parallel()
	floor := time.Now()
	limits := Dispatch{MaxDispatchPerSecond: 2, DispatchBurst: 3}
	policy := Policy{
		PriorityTiers: []int{3}, MaxAttempts: 9, Retry: &Retry{}, DeadLetterTopicRef: testDeadLetter,
		RetentionSeconds: 60, DLQRetentionSeconds: 60, MaxConsumers: 1, Dispatch: limits,
	}
	if got := policy.Unenforced(); !SamePolicy(got, Policy{MaxConsumers: 1, Dispatch: limits}) {
		t.Errorf("a topic without absolute expiry still says %+v", got)
	}
	policy.AbsoluteExpiry, policy.VisibilityFloor = true, &floor
	if got := policy.Unenforced(); !SamePolicy(got, Policy{AbsoluteExpiry: true, RetentionSeconds: 60, VisibilityFloor: &floor, MaxConsumers: 1, Dispatch: limits}) {
		t.Errorf("a topic with absolute expiry says %+v", got)
	}
}

func TestPrioritiesOfAPolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tiers   []int
		allowed []int // of -1 to 11
		lowest  int
	}{
		{nil, []int{-1, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, 0},
		{[]int{0, 3}, []int{0, 3}, 0},
		{[]int{1, 3, 5}, []int{1, 3, 5}, 1},
		{[]int{9}, []int{9}, 9},
		{[]int{10}, []int{9, 10}, 9}, // stored by an older release
		{[]int{2, 10}, []int{2, 9, 10}, 2},
	} {
		var got []int
		policy := Policy{PriorityTiers: tc.tiers}
		for priority := -1; priority <= 11; priority++ {
			if policy.AllowsPriority(priority) {
				got = append(got, priority)
			}
		}
		if !slices.Equal(got, tc.allowed) {
			t.Errorf("tiers %v allow %v, want %v", tc.tiers, got, tc.allowed)
		}
		if lowest := policy.LowestPriority(); lowest != tc.lowest {
			t.Errorf("tiers %v: the lowest priority is %d, want %d", tc.tiers, lowest, tc.lowest)
		}
	}
}

func TestCheckDeadLetterTopic(t *testing.T) {
	t.Parallel()
	to := func(ref string) Policy { return Policy{DeadLetterTopicRef: ref} }
	topics := map[string]Policy{
		"last":    {},
		"middle":  to("last"),
		"home":    to("events"),
		"farther": to("home"),
		"dangles": to("nowhere"),
		"ring-1":  to("ring-2"),
		"ring-2":  to("ring-1"),
		"logs":    {AbsoluteExpiry: true, DeadLetterTopicRef: "events"},
		"to-logs": to("logs"),
	}
	lookup := func(name string) (Policy, bool, error) { policy, ok := topics[name]; return policy, ok, nil }
	for ref, way := range map[string]string{
		"":        "",
		"last":    "",
		"middle":  "",
		"nowhere": "", // it may be created later
		"dangles": "",
		"ring-1":  "", // a circle that events is not a part of
		"logs":    "", // which keeps its dead letters
		"to-logs": "",
		"events":  "events",
		"home":    "home, events",
		"farther": "farther, home, events",
	} {
		err := CheckDeadLetterTopic("events", ref, lookup)
		if way == "" && err != nil || way != "" && (refusedField(err) != testFieldDeadLetter || !strings.HasSuffix(err.Error(), "leads back to this topic: "+way)) {
			t.Errorf("events -> %q: %v, want the way %q", ref, err, way)
		}
	}
	fault := errors.New("read fault")
	if err := CheckDeadLetterTopic("events", "last", func(string) (Policy, bool, error) { return Policy{}, false, fault }); !errors.Is(err, fault) {
		t.Errorf("a topic that cannot be read: %v", err)
	}
}
