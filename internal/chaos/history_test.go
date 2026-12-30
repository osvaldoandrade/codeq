package chaos

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHistory_AppendNumbersOperationsInOrder(t *testing.T) {
	var h History
	if seq := h.Append(Op{Kind: KindCreate}); seq != 1 {
		t.Fatalf("first Append = %d, want 1", seq)
	}
	if seq := h.Append(Op{Kind: KindClaim}); seq != 2 {
		t.Fatalf("second Append = %d, want 2", seq)
	}
	ops := h.Ops()
	if len(ops) != 2 || h.Len() != 2 || ops[0].Seq != 1 || ops[1].Kind != KindClaim {
		t.Fatalf("Ops() = %+v", ops)
	}
	// The copy is the caller's: changing it leaves the history alone.
	ops[0].Kind = KindNack
	if h.Ops()[0].Kind != KindCreate {
		t.Fatal("Ops() returned the history's own slice")
	}
}

func TestHistory_ConcurrentAppends(t *testing.T) {
	var h History
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				h.Append(Op{Kind: KindCreate})
			}
		}()
	}
	wg.Wait()
	seen := map[int]bool{}
	for _, op := range h.Ops() {
		seen[op.Seq] = true
	}
	if len(seen) != 800 {
		t.Fatalf("%d distinct sequence numbers for 800 operations", len(seen))
	}
}

func TestWriteJSONL_OneObjectPerLine(t *testing.T) {
	r := validRun()
	var buf bytes.Buffer
	if err := WriteJSONL(&buf, r.ops); err != nil {
		t.Fatalf("WriteJSONL: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != len(r.ops) {
		t.Fatalf("%d lines for %d operations", len(lines), len(r.ops))
	}
	var back []Op
	for _, line := range lines {
		var op Op
		if err := json.Unmarshal([]byte(line), &op); err != nil {
			t.Fatalf("line is not an operation: %v\n%s", err, line)
		}
		back = append(back, op)
	}
	// What was written is enough to judge the run again.
	if rep := Check(back, r.final, bothSchedules()); !rep.OK() {
		t.Fatalf("the history read back is judged differently: %v", rep.Violations)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrShortWrite }

func mustZone(t *testing.T) *time.Location {
	t.Helper()
	return time.FixedZone("BRT", -3*60*60)
}

func TestWriteJSONL_ReturnsTheWriteError(t *testing.T) {
	if err := WriteJSONL(failingWriter{}, []Op{{Kind: KindCreate}}); err == nil {
		t.Fatal("a failed write was not reported")
	}
}

func TestTask_SameComparesInstantsNotZones(t *testing.T) {
	a := task("t", cmdMain, "l", 100)
	b := a
	b.CreatedAt = a.CreatedAt.In(mustZone(t))
	if !a.same(b) {
		t.Fatal("the same instant in another zone is not the same task")
	}
	b.Attempts++
	if a.same(b) {
		t.Fatal("tasks with different attempts are the same")
	}
	c := a
	c.UpdatedAt = c.UpdatedAt.Add(1)
	if a.same(c) {
		t.Fatal("tasks updated at different instants are the same")
	}
}

func TestSummarize(t *testing.T) {
	ops := []Op{
		{Kind: KindCreate, Outcome: Ack, Task: &Task{}, Batched: true},
		{Kind: KindCreate, Outcome: Unknown, Status: 504, Error: "outcome_unknown", Batched: true},
		{Kind: KindCreate, Outcome: Unknown, Status: 504, Error: "outcome_unknown"},
		{Kind: KindCreate, Outcome: Unknown, Error: "timeout"},
		{Kind: KindCreate, Outcome: NotWritten, Status: 503, Error: "leader_unavailable"},
		{Kind: KindResult, Outcome: Rejected, Status: 403},
		{Kind: KindFault, Fault: "kill"},
	}
	tally := Summarize(ops, DefaultOptions())
	if tally.InBatches != 2 || tally.Batched != 1 {
		t.Fatalf("%d creates came in a batch and %d of them were acknowledged, want 2 and 1", tally.InBatches, tally.Batched)
	}
	if tally.Faults != 1 || tally.Counts[KindCreate][Ack] != 1 || tally.Counts[KindCreate][Unknown] != 3 || tally.Counts[KindCreate][NotWritten] != 1 || tally.Counts[KindResult][Rejected] != 1 {
		t.Fatalf("Summarize = %+v", tally)
	}
	text := tally.String()
	for _, want := range []string{"faults injected: 1", "create   ack 1, rejected 0, not written 1, unknown 3", "result   ack 0, rejected 1, not written 0, unknown 0", "2 x create 504 outcome_unknown", "acknowledged in a batch: 1\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	}
	// The most frequent unknown outcome comes first.
	if strings.Index(text, "outcome_unknown") > strings.Index(text, "timeout") {
		t.Errorf("unknown outcomes are not ordered by count:\n%s", text)
	}
}

// What a run says about the batches depends on whether it had any: a run of a few
// seconds can end before a producer sends its first one.
func TestBatchesDidNothing(t *testing.T) {
	creates := func(n int) map[Kind]map[Outcome]int { return map[Kind]map[Outcome]int{KindCreate: {Ack: n}} }
	for _, c := range []struct {
		name  string
		tally Tally
		want  bool
	}{
		{"a short run without a batch", Tally{Counts: creates(67)}, false},
		{"a long run without a batch", Tally{Counts: creates(createsWithABatch)}, true},
		{"batches of which nothing was acknowledged", Tally{Counts: map[Kind]map[Outcome]int{KindCreate: {Ack: 60, Rejected: 7}}, InBatches: 7}, true},
		{"a batch that was acknowledged", Tally{Counts: creates(67), InBatches: 7, Batched: 5}, false},
		{"a long run with batches", Tally{Counts: creates(5000), InBatches: 900, Batched: 880}, false},
	} {
		if got := c.tally.BatchesDidNothing(); got != c.want {
			t.Errorf("%s: BatchesDidNothing = %v, want %v", c.name, got, c.want)
		}
	}
}

// The valid run sends one named create twice (the retry is answered with the
// task the first copy made) and one idempotent create twice (likewise), joins
// one deduplicated create, delivers three tasks more than once, and creates one
// task for a queue that is paused for about a second. Its two schedules fire
// three slots and nine; five of the nine had to wait until the slot after them
// had come as well.
func TestSummarize_CountsWhatTheRunExercised(t *testing.T) {
	tally := Summarize(validRun().ops, bothSchedules())
	if tally.Resent != 2 || tally.Replayed != 2 || tally.Joined != 1 {
		t.Errorf("resent %d, replayed %d, joined %d; want 2, 2, 1", tally.Resent, tally.Replayed, tally.Joined)
	}
	if tally.Deliveries != 25 || tally.Redelivered != 3 || tally.Slots != 12 || tally.CaughtUp != 5 {
		t.Errorf("deliveries %d, redelivered %d, slots %d, caught up %d; want 25, 3, 12, 5", tally.Deliveries, tally.Redelivered, tally.Slots, tally.CaughtUp)
	}
	if tally.Held != 1 || tally.HeldFor != 980*time.Millisecond || tally.HeldBack != 1 {
		t.Errorf("held %d queues for %s with %d creates; want 1, 980ms, 1", tally.Held, tally.HeldFor, tally.HeldBack)
	}
	for _, want := range []string{
		"creates sent again: 2 (2 answered", "joined by deduplication: 1", "deliveries: 25 (3 tasks", "schedule slots seen: 12 (5 fired",
		"pause-queue ack 2", "resume-queue ack 1", "pauses confirmed: 1 (980ms in all, with 1 creates",
	} {
		if !strings.Contains(tally.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, tally.String())
		}
	}
}

// With several shards the pause of the valid run counts for as long as one node leads
// them all.
func TestSummarize_CountsPausesUnderOneLeader(t *testing.T) {
	opt := bothSchedules()
	opt.Shards = 4
	if tally := Summarize(validRun().ops, opt); tally.Held != 0 {
		t.Errorf("held %d queues although no node led every shard", tally.Held)
	}
	tally := Summarize(validRun().oneLeader(6600, 7000).ops, opt)
	if tally.Held != 1 || tally.HeldFor != 400*time.Millisecond || tally.HeldBack != 1 {
		t.Errorf("held %d queues for %s with %d creates; want 1, 400ms, 1", tally.Held, tally.HeldFor, tally.HeldBack)
	}
}

// One task waits when its cancels arrive. Three are in the hands of a worker,
// and one of those workers stops; the cancel of a finished task counts for
// neither.
func TestSummarize_CountsWhereCancelsFindTheirTasks(t *testing.T) {
	tally := Summarize(cancelledRun().ops, bothSchedules())
	if tally.CancelledWaiting != 1 || tally.CancelledHeld != 3 || tally.Stopped != 1 {
		t.Errorf("waiting %d, held %d, stopped %d; want 1, 3, 1", tally.CancelledWaiting, tally.CancelledHeld, tally.Stopped)
	}
	for _, want := range []string{"cancel   ack 5, rejected 1, not written 0, unknown 1", "heartbeat ack 2", "cancelled while they waited: 1; while a worker held them: 3 (1 of them"} {
		if !strings.Contains(tally.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, tally.String())
		}
	}
}

// Nine tasks with a concurrency key are handed out. Twice that is the second of the
// two that may run, and twice the first task of the ordered key comes back to the
// front of its line.
func TestSummarize_CountsWhatTheKeysDid(t *testing.T) {
	opt := bothSchedules()
	opt.OrderedCommand = cmdOrdered
	tally := Summarize(keyedRun().ops, opt)
	if tally.Keyed != 9 || tally.Filled != 2 || tally.BackInLine != 2 {
		t.Errorf("keyed %d, filled %d, back in line %d; want 9, 2, 2", tally.Keyed, tally.Filled, tally.BackInLine)
	}
	if want := "concurrency key: 9 (2 filled a key with a limit above one); ordered tasks delivered again while a later one waited: 2"; !strings.Contains(tally.String(), want) {
		t.Errorf("summary lacks %q:\n%s", want, tally.String())
	}
	// Without an ordered queue nothing is in line.
	if tally := Summarize(keyedRun().ops, bothSchedules()); tally.Keyed != 9 || tally.BackInLine != 0 {
		t.Errorf("keyed %d, back in line %d without an ordered queue; want 9, 0", tally.Keyed, tally.BackInLine)
	}
}
