package audit

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var testNow = time.Date(2026, 12, 25, 10, 0, 0, 123456789, time.UTC)

var testSubject = Subject{
	TenantID: "acme", Actor: "ops@acme", Action: DLQRequeue, Target: "SEND_INVOICE", RequestID: "req-1",
}

// openTest opens an entry whose clock moves on by one second with every look,
// so a test sees when the time of the record was taken.
func openTest(kept bool) *Entry {
	at := testNow.Add(-time.Second)
	return Open(testSubject, kept, func() time.Time { at = at.Add(time.Second); return at })
}

func TestActionsAreUniqueDottedNames(t *testing.T) {
	name := regexp.MustCompile(`^[a-z]+(\.[a-z]+(_[a-z]+)*)+$`)
	seen := map[Action]bool{}
	for _, action := range Actions() {
		if !name.MatchString(string(action)) || seen[action] {
			t.Errorf("action %q is not unique or not lowercase words joined by dots and underscores", action)
		}
		seen[action] = true
	}
	if !seen[TopicUpsert] || !seen[DLQRequeue] {
		t.Fatalf("Actions() = %v misses declared actions", Actions())
	}
	Actions()[0] = "changed"
	if Actions()[0] != TopicUpsert {
		t.Fatal("a caller of Actions can change the list")
	}
}

// The verdict and the outcome for every way in which an action can end.
func TestCloseDecidesWhatTheTrailSays(t *testing.T) {
	var (
		success  = Answer{}
		refusal  = Answer{Code: domain.ErrTopicInUse.Code}
		unknown  = Answer{Code: domain.ErrOutcomeUnknown.Code}
		failure  = Answer{Code: domain.ErrInternal.Code}
		noLeader = Answer{Code: domain.ErrLeaderUnavailable.Code}
		relayed  = Answer{Relayed: true}
		cut      = Answer{Cut: true}
	)
	nothing := func(*Entry) {}
	unchanged := func(e *Entry) { e.Versions(4, 4) }
	stage := func(e *Entry) { e.Stage(func(Record) error { return nil }) }
	commit := func(e *Entry) { stage(e); e.Applied() }
	absent := func(e *Entry) { e.Versions(0, 0); commit(e) }
	cannotStage := func(e *Entry) { e.Stage(func(Record) error { return errors.New("no room") }); e.Applied() }
	count := func(n int) func(*Entry) { return func(e *Entry) { e.Count("requeued", n) } }
	countAndCommit := func(n int) func(*Entry) { return func(e *Entry) { count(n)(e); commit(e) } }
	countAndStage := func(n int) func(*Entry) { return func(e *Entry) { count(n)(e); stage(e) } }
	handOn := func(e *Entry) { count(64)(e); e.HandedOn() }

	for _, tc := range []struct {
		name    string
		act     func(*Entry)
		answer  Answer
		verdict Verdict
		outcome Outcome
	}{
		{"done after its commit", nothing, success, Owed, Succeeded},
		{"done in one batch with its record", commit, success, Settled, Succeeded},
		{"done, and the batch did not take the record", cannotStage, success, Owed, Succeeded},
		{"done, and then the server failed", commit, failure, Settled, Succeeded},
		{"done, and then the client left", commit, cut, Settled, Succeeded},
		{"done without the record, and then the client left", cannotStage, cut, Owed, Succeeded},
		{"nothing to change", unchanged, success, Silent, ""},
		{"already so", (*Entry).Unchanged, success, Silent, ""},
		{"nothing to remove", absent, success, Silent, ""},
		{"counted some", count(64), success, Owed, Succeeded},
		{"counted none", count(0), success, Silent, ""},
		{"counted some, and then its last commit", countAndCommit(64), success, Owed, Succeeded},
		{"counted none, so the last commit is the whole action", countAndCommit(0), success, Settled, Succeeded},

		{"refused by a rule", nothing, refusal, Owed, Refused},
		{"refused with its batch, so the record in it is lost too", stage, refusal, Owed, Refused},
		{"refused before it counted any", count(0), refusal, Owed, Refused},
		{"refused after some commits", count(64), refusal, Owed, Partial},
		{"refused with its last batch after some commits", countAndStage(64), refusal, Owed, Partial},

		{"unknown: the record shares the fate of the batch", stage, unknown, Settled, Unknown},
		{"unknown after its commit", nothing, unknown, Owed, Unknown},
		{"unknown on the way", count(64), unknown, Owed, Unknown},
		{"unknown in the last batch after some commits", countAndStage(64), unknown, Owed, Unknown},
		{"unknown, and nothing to change", unchanged, unknown, Silent, ""},

		{"failed", nothing, failure, Silent, ""},
		{"failed with its batch", stage, failure, Silent, ""},
		{"failed on the way", count(64), failure, Owed, Partial},
		{"failed with its last batch after some commits", countAndStage(64), failure, Owed, Partial},
		{"no leader", nothing, noLeader, Silent, ""},
		{"the leader left on the way", count(64), noLeader, Owed, Partial},
		{"the client left before it began", nothing, cut, Silent, ""},
		{"the client left on the way", count(64), cut, Owed, Partial},
		{"ran on the leader", nothing, relayed, Silent, ""},
		{"ran on the leader after a refused batch here", stage, relayed, Silent, ""},
		{"ran here in part, then on the leader", count(64), relayed, Owed, Partial},
		{"begun here, and another node has the record of all of it", handOn, success, Silent, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := openTest(true)
			tc.act(entry)
			record, verdict := entry.Close(tc.answer)
			if verdict != tc.verdict || record.Outcome != tc.outcome {
				t.Fatalf("verdict %d, outcome %q; want %d, %q", verdict, record.Outcome, tc.verdict, tc.outcome)
			}
			if verdict == Silent {
				return
			}
			code := tc.answer.Code
			if tc.outcome == Succeeded {
				code = ""
			}
			if record.Code != code {
				t.Errorf("code %q, want %q", record.Code, code)
			}
			if !record.At.Equal(testNow) || record.ID == "" {
				t.Errorf("record has time %v and ID %q", record.At, record.ID)
			}
			if record.TenantID != "acme" || record.Actor != "ops@acme" || record.Action != DLQRequeue || record.Target != "SEND_INVOICE" || record.RequestID != "req-1" {
				t.Errorf("record %+v lost what was known before the action", record)
			}
		})
	}
}

// An action that hands something out is on record before it does, and the trail
// always says how it ended: under the same ID and the same time, so that the second
// record replaces the first.
func TestAnAnnouncedActionAlwaysSaysHowItEnded(t *testing.T) {
	stop := func(sent int) func(*Entry) {
		return func(e *Entry) { e.Count(DetailBytes, sent); e.Interrupted() }
	}
	for _, tc := range []struct {
		name    string
		act     func(*Entry)
		answer  Answer
		outcome Outcome
	}{
		{"all of it was sent", func(e *Entry) { e.Count(DetailBytes, 64) }, Answer{}, Succeeded},
		{"it ended on the way", stop(64), Answer{}, Partial},
		{"it ended before the first byte", stop(0), Answer{}, Partial},
		{"nobody counted", func(*Entry) {}, Answer{Cut: true}, Partial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := openTest(true)
			var announced Record
			if err := entry.Announce(func(r Record) error { announced = r; return nil }); err != nil {
				t.Fatal(err)
			}
			if announced.Outcome != Unknown || !announced.At.Equal(testNow) || announced.ID == "" {
				t.Fatalf("announced %+v, want a record whose outcome is unknown", announced)
			}
			tc.act(entry)
			record, verdict := entry.Close(tc.answer)
			if verdict != Owed || record.Outcome != tc.outcome || record.ID != announced.ID || !record.At.Equal(announced.At) {
				t.Fatalf("verdict %d, record %+v; want the outcome %q in place of %+v", verdict, record, tc.outcome, announced)
			}
		})
	}
}

func TestAnActionThatCannotBeAnnouncedDoesNotBegin(t *testing.T) {
	entry, refused := openTest(true), errors.New("no quorum")
	if err := entry.Announce(func(Record) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("Announce = %v, want %v", err, refused)
	}
	if record, verdict := entry.Close(Answer{Code: domain.ErrLeaderUnavailable.Code}); verdict != Silent {
		t.Fatalf("verdict %d, record %+v; want nothing about an action that did not begin", verdict, record)
	}
}

// A cluster that does not take records yet still has them in its log, so the
// facts are the same and only the write is left out.
func TestAnEntryThatIsNotKeptIsNeverWritten(t *testing.T) {
	entry := openTest(false)
	entry.Stage(func(Record) error { t.Error("staged a record that nobody may write"); return nil })
	if record, verdict := entry.Close(Answer{}); verdict != Settled || record.Outcome != Succeeded {
		t.Fatalf("verdict %d, outcome %q; want a record for the log only", verdict, record.Outcome)
	}
	if err := entry.Announce(func(Record) error { return errors.New("announced a record that nobody may write") }); err != nil {
		t.Fatal(err)
	}
	refused, verdict := openTest(false).Close(Answer{Code: domain.ErrTaskNotFound.Code})
	if verdict != Settled || refused.Outcome != Refused {
		t.Fatalf("verdict %d, outcome %q; want a refusal for the log only", verdict, refused.Outcome)
	}
}

// Every code of the API is classified here by hand, so a new one makes its
// author decide whether it is the refusal of a rule.
func TestEveryErrorCodeIsARefusalOrAStop(t *testing.T) {
	refusals := []*domain.Error{
		domain.ErrEventTypeNotAllowed, domain.ErrWebhookNotAllowed, domain.ErrNotLeaseOwner, domain.ErrBatchRefused,
		domain.ErrNotFound, domain.ErrTaskNotFound,
		domain.ErrTaskInProgress, domain.ErrTaskNotInProgress, domain.ErrTaskAlreadyFinished, domain.ErrTaskNotInDLQ, domain.ErrCancelNotRequested,
		domain.ErrIdempotencyConflict, domain.ErrTaskIDConflict, domain.ErrTopicInUse, domain.ErrSubscriptionInUse, domain.ErrTaskExpired,
		domain.ErrValidationFailed, domain.ErrStorageCapacity, domain.ErrAbsoluteExpiryCapacity, domain.ErrQueueFull, domain.ErrQuotaExceeded,
		domain.ErrMemberRefused, domain.ErrQuorumAtRisk,
		domain.ErrBackupInProgress, domain.ErrLeadershipSplit,
	}
	classes := map[string]ending{domain.ErrOutcomeUnknown.Code: unsure}
	for _, e := range refusals {
		classes[e.Code] = refused
	}
	for code := range stops {
		if _, twice := classes[code]; twice {
			t.Errorf("code %s is a refusal and a stop", code)
		}
		classes[code] = stopped
	}
	for _, code := range domain.ErrorCodes() {
		want, classified := classes[code]
		if !classified {
			t.Errorf("code %s is not classified: add it to the refusals above, or to stops when no rule about the action is behind it", code)
			continue
		}
		if got := endingOf(Answer{Code: code}); got != want {
			t.Errorf("code %s ends an action as %d, want %d", code, got, want)
		}
	}
	if len(classes) != len(domain.ErrorCodes()) {
		t.Errorf("%d codes are classified and the API has %d", len(classes), len(domain.ErrorCodes()))
	}
}

func TestAnEntryNotesFacts(t *testing.T) {
	entry := openTest(true)
	entry.Versions(3, 4)
	entry.Count("requeued", 64)
	entry.Count("requeued", 10)
	entry.Flag("remaining", true)
	entry.Text("command", "SEND_INVOICE")
	entry.Text("reason", "")
	record, _ := entry.Close(Answer{})
	if record.VersionBefore != 3 || record.VersionAfter != 4 {
		t.Errorf("versions %d and %d, want 3 and 4", record.VersionBefore, record.VersionAfter)
	}
	if got := encode(t, record.Detail); got != `{"command":"SEND_INVOICE","remaining":true,"requeued":74}` {
		t.Errorf("detail %s", got)
	}

	named := openTest(true)
	named.Target("node-4")
	if record, _ := named.Close(Answer{}); record.Target != "node-4" {
		t.Errorf("the target is %q, want the one that was noted", record.Target)
	}

	refused := openTest(true)
	refused.Versions(3, 4)
	if record, _ := refused.Close(Answer{Code: domain.ErrTopicInUse.Code}); record.VersionBefore != 3 || record.VersionAfter != 0 {
		t.Errorf("a refused action left versions %d and %d, want 3 and none", record.VersionBefore, record.VersionAfter)
	}
}

// The record in the batch and the one of the log are the same, also when an
// action comes to its batch a second time.
func TestStageKeepsOneRecord(t *testing.T) {
	entry := openTest(true)
	var staged []Record
	keep := func(r Record) error { staged = append(staged, r); return nil }
	entry.Stage(keep)
	entry.Stage(keep)
	if len(staged) != 1 || staged[0].Outcome != Succeeded || !staged[0].At.Equal(testNow) {
		t.Fatalf("staged %+v, want one successful record at %v", staged, testNow)
	}
	closed, verdict := entry.Close(Answer{})
	if verdict != Settled || encode(t, closed) != encode(t, staged[0]) {
		t.Fatalf("the closed record %+v is not the staged one %+v", closed, staged[0])
	}

	unchanged := openTest(true)
	unchanged.Versions(4, 4)
	unchanged.Stage(func(Record) error { t.Error("staged a record of an action that changed nothing"); return nil })
}

func TestTheContextCarriesTheEntry(t *testing.T) {
	entry := openTest(true)
	if FromContext(NewContext(t.Context(), entry)) != entry {
		t.Fatal("the context lost the entry")
	}
	none := FromContext(context.Background())
	if none != nil {
		t.Fatalf("a context without an entry gave %+v", none)
	}
	// Code that also runs without an administrator notes facts all the same.
	none.Target("t")
	none.Unchanged()
	none.Applied()
	none.HandedOn()
	none.Versions(1, 2)
	none.Count("n", 1)
	none.Flag("f", true)
	none.Text("t", "v")
	none.Stage(func(Record) error { t.Error("staged the record of no action"); return nil })
	none.Interrupted()
	if err := none.Announce(func(Record) error { return errors.New("announced no action") }); err != nil {
		t.Fatal(err)
	}
	if _, verdict := none.Close(Answer{}); verdict != Silent {
		t.Fatalf("verdict %d without an entry, want Silent", verdict)
	}
}

// What a client sends into a record is cut to a bound, between characters.
func TestTextsAreBounded(t *testing.T) {
	long := strings.Repeat("é", 10_000)
	entry := Open(Subject{Actor: long, Target: long, RequestID: long}, true, time.Now)
	entry.Text("reason", long)
	record, _ := entry.Close(Answer{})
	reason, _ := record.Detail["reason"].(string)
	noted := openTest(true)
	noted.Target(long)
	late, _ := noted.Close(Answer{})
	for name, tc := range map[string]struct {
		text  string
		limit int
	}{
		"actor":     {record.Actor, maxNameLength},
		"target":    {record.Target, maxNameLength},
		"requestId": {record.RequestID, maxRequestIDLength},
		"reason":    {reason, maxTextLength},

		"target that is noted later": {late.Target, maxNameLength},
	} {
		if n := utf8.RuneCountInString(tc.text); n != tc.limit || !utf8.ValidString(tc.text) || !strings.HasSuffix(tc.text, "é"+ellipsis) {
			t.Errorf("%s has %d characters and ends in %q, want %d and a mark for the cut", name, n, tc.text[len(tc.text)-8:], tc.limit)
		}
	}
	for text, want := range map[string]string{
		"":                       "",
		"nightly drain":          "nightly drain",
		strings.Repeat("x", 500): strings.Repeat("x", 500),
		strings.Repeat("x", 501): strings.Repeat("x", 499) + ellipsis,
		"half \xc3":              "half \uFFFD",
	} {
		if got := bounded(text, maxTextLength); got != want {
			t.Errorf("bounded(%.20q) = %q, want %q", text, got, want)
		}
	}
}

// The fields of the stored record are part of the contract of the read route.
func TestTheRecordHasOnlyTheFieldsOfTheContract(t *testing.T) {
	entry := openTest(true)
	entry.Versions(1, 2)
	entry.Flag("paused", true)
	record, _ := entry.Close(Answer{Code: domain.ErrOutcomeUnknown.Code})
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(encode(t, record)), &fields); err != nil {
		t.Fatal(err)
	}
	var got []string
	for name := range fields {
		got = append(got, name)
	}
	slices.Sort(got)
	want := []string{"action", "actor", "at", "code", "detail", "id", "outcome", "requestId", "target", "tenantId", "versionAfter", "versionBefore"}
	if !slices.Equal(got, want) {
		t.Fatalf("a record has the fields %v, want %v", got, want)
	}
}

// A filter has to match as a whole. Only the case of a target does not count,
// because a command names the same queue in any case.
func TestAQuerySelectsByActionActorAndTarget(t *testing.T) {
	record := Record{Action: QueuePause, Actor: "Jane", Target: "SEND_INVOICE"}
	for name, tc := range map[string]struct {
		query Query
		want  bool
	}{
		"no filter":              {Query{}, true},
		"its action":             {Query{Action: QueuePause}, true},
		"another action":         {Query{Action: QueueResume}, false},
		"its target":             {Query{Target: "SEND_INVOICE"}, true},
		"its target, lower case": {Query{Target: "send_invoice"}, true},
		"a part of its target":   {Query{Target: "SEND"}, false},
		"its actor":              {Query{Actor: "Jane"}, true},
		"its actor, lower case":  {Query{Actor: "jane"}, false},
		"another actor":          {Query{Actor: "Joe", Action: QueuePause, Target: "SEND_INVOICE"}, false},
		"all three":              {Query{Action: QueuePause, Actor: "Jane", Target: "send_invoice"}, true},
		"its action only":        {Query{Action: QueuePause, Target: "SEND_MAIL"}, false},
		"its target only":        {Query{Action: QueueResume, Target: "SEND_INVOICE"}, false},
	} {
		if got := tc.query.Selects(record); got != tc.want {
			t.Errorf("%s: Selects = %t, want %t", name, got, tc.want)
		}
	}
}

func encode(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
