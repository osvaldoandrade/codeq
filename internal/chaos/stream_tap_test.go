//go:build chaos && unix

package chaos

import (
	"testing"
	"time"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A lease runs out, and the same worker gets the task again while the answer to its last
// heartbeat is still on the way. That answer is a refusal, which is right, and it must not
// count against the delivery that runs now. The refusal of a heartbeat for that one does.
func TestWiretap_TheRefusalOfAHeartbeat(t *testing.T) {
	const id, worker = "t-again", "w1"
	for name, tc := range map[string]struct {
		asksAgain bool // the worker asks to keep the new delivery too
		beats     int
		wrong     bool
	}{
		"of the delivery before":     {false, 0, false},
		"of the delivery that it is": {true, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			history := &History{}
			tap := newWiretap(nil, worker, history)
			w := &streamWorker{name: worker, history: history, tap: tap, running: map[string]string{}}
			tap.told = w.told
			stream := tapped{tap: tap, node: "n1"}
			deliver := func(attempt int32, since time.Duration) {
				tap.note(&workerv1.Task{Id: id, Attempts: attempt})
				leased := time.Now().Add(-since)
				w.running[id] = deliveryTo(worker, id, int(attempt))
				history.Append(Op{
					Kind: KindClaim, Client: worker, Worker: worker, Node: "n1", Start: leased, End: leased.Add(time.Millisecond),
					Outcome: Ack, LeaseSeconds: streamLease, Delivery: w.running[id],
					Task: &Task{ID: id, Command: commandStreams, Status: StatusInProgress, WorkerID: worker, UpdatedAt: leased},
				})
			}
			beat := &workerv1.Heartbeat{TaskId: id, ExtendSeconds: streamLease}

			deliver(1, 3*streamLease*time.Second)
			tap.asks(beat)
			deliver(2, time.Second)
			if tc.asksAgain {
				tap.asks(beat)
			}
			stream.lease(&workerv1.HeartbeatAck{TaskId: id, Refusal: &workerv1.Refusal{Code: domain.ErrTaskNotInProgress.Code}})

			beats := 0
			for _, op := range history.Ops() {
				if op.Kind == KindHeartbeat {
					beats++
				}
			}
			if beats != tc.beats {
				t.Errorf("%d heartbeats in the history, want %d", beats, tc.beats)
			}
			wrong := false
			for _, v := range Check(history.Ops(), FinalState{}, DefaultOptions()).Violations {
				wrong = wrong || v.Rule == "refused-from-holder"
			}
			if wrong != tc.wrong {
				t.Errorf("refused-from-holder: %v, want %v", wrong, tc.wrong)
			}
		})
	}
}
