package chaos

import (
	"slices"
	"strings"
	"testing"
)

func TestNotBackSince(t *testing.T) {
	const fault = 1000
	op := func(kind Kind, start, end int, outcome Outcome) Op {
		return Op{Kind: kind, Client: "c", Delivery: "d", Start: at(start), End: at(end), Outcome: outcome}
	}
	claim := op(KindClaim, 1100, 1200, Ack)
	for name, tc := range map[string]struct {
		ops  []Op
		back bool
	}{
		"nothing at all":                     {nil, false},
		"a create":                           {[]Op{op(KindCreate, 1100, 1200, Ack)}, true},
		"a create without an answer":         {[]Op{op(KindCreate, 1100, 1200, Unknown)}, false},
		"a create that began before":         {[]Op{op(KindCreate, 900, 1200, Ack)}, false},
		"only a create before the fault":     {[]Op{op(KindCreate, 100, 200, Ack)}, false},
		"a task and no end of it":            {[]Op{claim}, false},
		"a result":                           {[]Op{claim, op(KindResult, 1300, 1400, Ack)}, true},
		"a result that the server refused":   {[]Op{claim, op(KindResult, 1300, 1400, Rejected)}, false},
		"a nack":                             {[]Op{claim, op(KindNack, 1300, 1400, Ack)}, true},
		"a delivery that was given back":     {[]Op{claim, op(KindAbandon, 1300, 1400, Ack)}, true},
		"the result of an older task":        {[]Op{op(KindClaim, 800, 900, Ack), op(KindResult, 1300, 1400, Ack)}, false},
		"a task from before that came after": {[]Op{op(KindClaim, 990, 1200, Ack), op(KindResult, 1300, 1400, Ack)}, false},
		"a result of nobody knows what":      {[]Op{op(KindResult, 1300, 1400, Ack)}, false},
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

// The worker of d5 has its lease until about 4300 ms. What it says before that counts.
func TestCheck_I2_AHolderThatIsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		kind  Kind
		start int
		code  string
		wrong bool
	}{
		"a result, somebody else has it":         {KindResult, 2000, "not_lease_owner", true},
		"a result, nobody has it":                {KindResult, 2000, "task_not_in_progress", true},
		"a result, there is no such task":        {KindResult, 2000, "task_not_found", true},
		"a nack":                                 {KindNack, 2000, "not_lease_owner", true},
		"an abandon":                             {KindAbandon, 2000, "task_not_in_progress", true},
		"a heartbeat":                            {KindHeartbeat, 2000, "not_lease_owner", true},
		"a cancelled result that nobody wanted":  {KindResult, 2000, "cancel_not_requested", false},
		"the lease has ended":                    {KindResult, 5000, "not_lease_owner", false},
		"the lease ends while the answer is out": {KindResult, 4195, "not_lease_owner", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := validRun()
			r.followup(tc.kind, tc.start, tc.start+20, Rejected, "w1", "d5", "u-d")
			r.ops[len(r.ops)-1].Error = tc.code
			found := checkRun(r)
			if !tc.wrong {
				if len(found.Violations) > 0 {
					t.Errorf("%v", found.Violations)
				}
				return
			}
			wantViolation(t, found, i2, "refused-from-holder")
			if !strings.Contains(found.Violations[0].Detail, tc.code) {
				t.Errorf("the report does not say how: %v", found.Violations[0])
			}
		})
	}
	t.Run("an earlier try may have been applied", func(t *testing.T) {
		r := validRun()
		r.result(1900, 1950, Unknown, "w1", "d5", "u-d", StatusCompleted, "tok-d")
		r.followup(KindResult, 2000, 2020, Rejected, "w1", "d5", "u-d")
		r.ops[len(r.ops)-1].Error = "task_not_in_progress"
		if found := checkRun(r); len(found.Violations) > 0 {
			t.Errorf("%v", found.Violations)
		}
	})
}

// The server knows a worker by its name, not by its delivery: the late answer to a lease
// that ran out ends the lease that the same worker has now.
func TestCheck_I2_LateAnswerOfTheSameWorker(t *testing.T) {
	for name, tc := range map[string]struct {
		worker      string
		start, end  int
		sent, heard int // the late result
		outcome     Outcome
		wrong       bool
	}{
		"its result ends the new lease":        {"w1", 6000, 6010, 6100, 6120, Ack, false},
		"its result may have ended it":         {"w1", 6000, 6010, 5900, 5990, Unknown, false},
		"its result was refused":               {"w1", 6000, 6010, 6100, 6120, Rejected, true},
		"its result was stored before the new": {"w1", 6000, 6010, 5900, 5990, Ack, true},
		"the result of another worker":         {"w2", 6000, 6010, 6100, 6120, Ack, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := validRun()
			r.claim(tc.start, tc.end, "w1", "d5-again", taskLapsed, 2)
			r.followup(KindHeartbeat, tc.start+200, tc.start+220, Rejected, "w1", "d5-again", "u-d")
			r.ops[len(r.ops)-1].Error = "task_not_in_progress"
			r.result(tc.sent, tc.heard, tc.outcome, tc.worker, "d-late", "u-d", StatusCompleted, "tok-late")
			said := false
			for _, v := range checkRun(r).Violations {
				said = said || v.Rule == "refused-from-holder"
			}
			if said != tc.wrong {
				t.Errorf("refused-from-holder: %v, want %v", said, tc.wrong)
			}
		})
	}
}

func TestCheck_I2_OneClaimThatCameTwice(t *testing.T) {
	r := validRun()
	r.claim(1350, 1360, "w1", "d5", taskLapsed, 1)
	wantViolation(t, checkRun(r), i2, "one-claim-delivered-twice")
}

// What a server may say to a valid request, over HTTP and on a stream, and what not.
func TestCheck_I9_AnswersThatBlameTheClient(t *testing.T) {
	onAStream := func(asked Kind) Op { return Op{Kind: KindRefusal, Refused: asked} }
	for name, tc := range map[string]struct {
		op     Op
		status int
		code   string
		wrong  bool
	}{
		"a create, not valid":                  {Op{Kind: KindCreate}, 400, "invalid_request", true},
		"a create, not allowed":                {Op{Kind: KindCreate}, 403, "forbidden", true},
		"a create, another of its batch":       {Op{Kind: KindCreate}, 403, "batch_refused", true},
		"a create, the ID is taken":            {Op{Kind: KindCreate}, 409, "task_id_conflict", true},
		"a create, no token":                   {Op{Kind: KindCreate}, 401, "unauthorized", true},
		"a create, too many wait":              {Op{Kind: KindCreate}, 429, "queue_full", true},
		"a create, the volume is full":         {Op{Kind: KindCreate}, 429, "storage_capacity", false},
		"a create, no leader":                  {Op{Kind: KindCreate}, 503, "leader_unavailable", false},
		"a create, nobody knows":               {Op{Kind: KindCreate}, 504, "outcome_unknown", false},
		"a create on a stream":                 {onAStream(KindCreate), 400, "invalid_request", true},
		"a worker that is ready":               {onAStream(KindClaim), 403, "event_type_not_allowed", true},
		"a worker that is ready, no leader":    {onAStream(KindClaim), 503, "leader_unavailable", false},
		"a worker that is ready, too often":    {onAStream(KindClaim), 429, "rate_limited", true},
		"a result, not allowed":                {Op{Kind: KindResult}, 403, "forbidden", true},
		"a result, of somebody else":           {Op{Kind: KindResult}, 403, "not_lease_owner", false},
		"a result on a stream, a server error": {onAStream(KindResult), 500, "internal", true},
		"a result on a stream, it is finished": {onAStream(KindResult), 409, "task_not_in_progress", false},
		"a heartbeat, past a deadline":         {Op{Kind: KindHeartbeat}, 410, "task_expired", true},
		"a cancel of a finished task":          {Op{Kind: KindCancel}, 409, "task_already_finished", false},
		"a stream, no leader":                  {onAStream(KindStream), 503, "not_leader", false},
		"a stream, a bad greeting":             {onAStream(KindStream), 400, "FailedPrecondition: Hello expected", true},
		"a stream, a server error":             {onAStream(KindStream), 500, "internal", true},
	} {
		t.Run(name, func(t *testing.T) {
			r := validRun()
			op := tc.op
			op.Client, op.Start, op.End, op.Outcome, op.Status, op.Error = "c", at(7000), at(7010), Unknown, tc.status, tc.code
			r.add(op)
			found := checkRun(r)
			if !tc.wrong {
				if len(found.Violations) > 0 {
					t.Errorf("%v", found.Violations)
				}
				return
			}
			wantViolation(t, found, i9, "valid-request-refused")
			if !strings.Contains(found.Violations[0].Detail, tc.code) {
				t.Errorf("the report does not quote the answer: %v", found.Violations[0])
			}
		})
	}
}

// A create on a stream is answered with an ID. When no node returns the task, that is all
// there is, and not a second creation of the task.
func TestCheck_I3_ACreateOfWhichOnlyTheIDIsKnown(t *testing.T) {
	r := validRun()
	bare := Task{ID: taskNamed.ID, Logical: taskNamed.Logical}
	r.create(3250, 3270, Ack, Op{Logical: "a", TaskID: "t-a"}, &bare)
	if found := checkRun(r); len(found.Violations) > 0 {
		t.Errorf("%v", found.Violations)
	}
	lost := validRun()
	lost.create(3250, 3270, Ack, Op{Logical: "z", TaskID: "t-z"}, &Task{ID: "t-z", Logical: "z"})
	found := checkRun(lost)
	wantViolation(t, found, i1, "acked-task-missing")
	if len(found.Violations) != 1 {
		t.Errorf("want the missing task alone: %v", found.Violations)
	}
}

// The answer to a create has the ID of the task that it made, also when the create names
// none: an ID of somebody else sends the producer to the wrong task.
func TestCheck_I3_AnswerWithTheTaskOfAnother(t *testing.T) {
	r := validRun()
	r.create(7000, 7010, Ack, Op{Logical: "z"}, &taskNacked)
	wantViolation(t, checkRun(r), i3, "create-answered-other-task")
}
