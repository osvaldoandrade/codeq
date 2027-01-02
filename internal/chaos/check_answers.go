package chaos

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// checkFailures is I9: what the server says about a request that failed is
// true, so a client can decide by it whether to send the request again.
func (c *checker) checkFailures() {
	c.checkValidRequests()
	c.checkNotWritten()
	c.checkRefusedPublishes()
}

// checkValidRequests requires a failure that a fault caused to say so. Every
// request of the workload is valid, so a 400 blames the client for it and
// makes it give up the write, and a 500 hides what happened. The answers for
// a cluster that cannot take a request are 502, 503 and 504.
func (c *checker) checkValidRequests() {
	count, example, of := 0, "", map[string]int{}
	for i := range c.ops {
		op := &c.ops[i]
		if !blamesTheClient(op) {
			continue
		}
		count++
		what := string(op.Kind)
		if op.Kind == KindRefusal {
			what = string(op.Refused) + " on a stream"
		}
		of[fmt.Sprintf("%s: %d %q", what, op.Status, op.Error)]++
		if example == "" {
			example = fmt.Sprintf("the %s %s sent to %s at %s: %d %q", what, op.Client, op.Node, stamp(op.Start), op.Status, op.Error)
		}
	}
	if count == 0 {
		return
	}
	var all []string
	for _, answer := range sortedKeys(of) {
		all = append(all, fmt.Sprintf("%d x %s", of[answer], answer))
	}
	c.fail(i9, "valid-request-refused", "", "%d valid requests were answered as if something was wrong with them, or with an error of the server, for example %s (%s)",
		count, example, strings.Join(all, ", "))
}

// aboutTheTask are the codes with which the server refuses what a worker says of a task
// because of the state of the task. Whether that is so, other rules ask: I2 for the
// worker that holds the lease.
var aboutTheTask = map[string]bool{
	domain.ErrNotLeaseOwner.Code: true, domain.ErrTaskNotInProgress.Code: true,
	domain.ErrTaskNotFound.Code: true, domain.ErrCancelNotRequested.Code: true,
}

// neverDeserved are the answers that are wrong whatever was asked for.
var neverDeserved = map[int]bool{
	http.StatusBadRequest: true, http.StatusInternalServerError: true, http.StatusUnauthorized: true,
	http.StatusGone: true, http.StatusRequestEntityTooLarge: true, http.StatusUnprocessableEntity: true,
}

// blamesTheClient reports whether an answer is one that no fault explains and that no
// request of the workload deserves. All of them are well formed and have a token that
// covers them. No task has a deadline, no create names a task or a key of somebody
// else, and the workload stays below every limit but that of the volume.
func blamesTheClient(op *Op) bool {
	asked := op.Kind
	if asked == KindRefusal {
		asked = op.Refused
	}
	if asked == KindStream { // it ends because of the node, and never because of the client
		return op.Status != http.StatusServiceUnavailable
	}
	return neverDeserved[op.Status] || refusedForNothing(asked, op.Status, op.Error)
}

// refusedForNothing reports whether a create, a claim or the word of a worker on a task
// was refused although nothing that it is about gives a reason.
func refusedForNothing(asked Kind, status int, code string) bool {
	if asked != KindCreate && asked != KindClaim && (!settles(asked) || aboutTheTask[code]) {
		return false
	}
	switch status {
	case http.StatusForbidden, http.StatusNotFound, http.StatusConflict:
		return true
	case http.StatusTooManyRequests:
		return code != domain.ErrStorageCapacity.Code
	default:
		return false
	}
}

// settles reports whether an operation is one that only the holder of a lease may do.
func settles(kind Kind) bool {
	return kind == KindResult || kind == KindNack || kind == KindAbandon || kind == KindHeartbeat
}

// checkNotWritten requires a create the server said it did not write to have
// made no task, unless another copy of the create may have made it. For a
// result, a nack or an abandon the same follows from I1 and I2, which do not
// take a refused one as the reason for what happened to the task.
func (c *checker) checkNotWritten() {
	// refused holds the creates whose every copy was refused.
	refused := map[string]bool{}
	for i := range c.ops {
		op := &c.ops[i]
		if op.Kind != KindCreate {
			continue
		}
		others, seen := refused[op.Logical]
		refused[op.Logical] = op.Outcome.refused() && (others || !seen)
	}
	for _, id := range c.taskIDs() {
		for _, view := range c.views[id] {
			if view.Logical != "" && refused[view.Logical] {
				c.fail(i9, "refused-create-made-a-task", id, "the server refused every copy of create %s and said that it wrote nothing", view.Logical)
				break
			}
		}
	}
}
