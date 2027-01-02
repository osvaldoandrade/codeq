package chaos

import (
	"slices"
	"testing"
)

func TestNotBackSince(t *testing.T) {
	const fault = 1000
	op := func(kind Kind, start, end int, outcome Outcome) Op {
		return Op{Kind: kind, Client: "c", Start: at(start), End: at(end), Outcome: outcome}
	}
	for name, tc := range map[string]struct {
		ops  []Op
		back bool
	}{
		"nothing at all":                     {nil, false},
		"a create":                           {[]Op{op(KindCreate, 1100, 1200, Ack)}, true},
		"a create without an answer":         {[]Op{op(KindCreate, 1100, 1200, Unknown)}, false},
		"a create that began before":         {[]Op{op(KindCreate, 900, 1200, Ack)}, false},
		"only a create before the fault":     {[]Op{op(KindCreate, 100, 200, Ack)}, false},
		"a task and no end of it":            {[]Op{op(KindClaim, 1100, 1200, Ack)}, false},
		"a result":                           {[]Op{op(KindClaim, 1100, 1200, Ack), op(KindResult, 1300, 1400, Ack)}, true},
		"a result that the server refused":   {[]Op{op(KindResult, 1300, 1400, Rejected)}, false},
		"a nack":                             {[]Op{op(KindNack, 1300, 1400, Ack)}, true},
		"a delivery that was given back":     {[]Op{op(KindAbandon, 1300, 1400, Ack)}, true},
		"a create of somebody else":          {[]Op{{Kind: KindCreate, Client: "d", Start: at(1100), End: at(1200), Outcome: Ack}}, false},
		"an old answer and then a new error": {[]Op{op(KindCreate, 100, 200, Ack), op(KindCreate, 1100, 1200, Unknown)}, false},
	} {
		missing := notBackSince(tc.ops, []string{"c"}, at(fault))
		if want := []string{"c"}; tc.back && len(missing) > 0 || !tc.back && !slices.Equal(missing, want) {
			t.Errorf("%s: missing %v, and the client is back: %t", name, missing, tc.back)
		}
	}
	ops := []Op{{Kind: KindCreate, Client: "b", Start: at(1100), End: at(1200), Outcome: Ack}}
	if got := notBackSince(ops, []string{"a", "b", "c"}, at(fault)); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("missing %v, want a and c", got)
	}
}

// The first worker has the task of d5 until it lapses, and the second gets it at 6000 ms
// with d6. That is too early if the server had told the first one that it still has it.
func TestCheck_I2_ALeaseThatWasRenewed(t *testing.T) {
	for name, tc := range map[string]struct {
		outcome Outcome
		until   int
		tooSoon bool
	}{
		"it lasts past the next claim":    {Ack, 7000, true},
		"it was over before":              {Ack, 5000, false},
		"the server has refused to do so": {Rejected, 7000, false},
		"nobody knows":                    {Unknown, 7000, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := validRun()
			r.followup(KindHeartbeat, 4000, 4020, tc.outcome, "w1", "d5", "u-d")
			r.ops[len(r.ops)-1].LeaseUntil = at(tc.until)
			found := checkRun(r)
			if !tc.tooSoon {
				if len(found.Violations) > 0 {
					t.Errorf("%v", found.Violations)
				}
				return
			}
			wantViolation(t, found, i2, "delivered-under-valid-lease")
		})
	}
}
