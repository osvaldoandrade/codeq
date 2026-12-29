package chaos

import (
	"fmt"
	"net/http"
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
	count, example := 0, ""
	for i := range c.ops {
		op := &c.ops[i]
		if op.Status != http.StatusBadRequest && op.Status != http.StatusInternalServerError {
			continue
		}
		count++
		if example == "" {
			example = fmt.Sprintf("the %s %s sent to %s at %s: %d %q", op.Kind, op.Client, op.Node, stamp(op.Start), op.Status, op.Error)
		}
	}
	if count > 0 {
		c.fail(i9, "valid-request-refused", "", "%d valid requests were answered 400 or 500, for example %s", count, example)
	}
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
