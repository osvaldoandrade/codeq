package access

import (
	"fmt"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// readyQueues lists queues and returns each as "<command> <ready tasks>", after its
// tenant when the list names that.
func readyQueues(s *suite.Suite, token, more string) []string {
	s.T.Helper()
	ready := []string{}
	for _, q := range s.QueueList(token, more, 500) {
		entry := fmt.Sprint(q["command"], " ", q["ready"])
		if tenant, named := q["tenantId"]; named {
			entry = fmt.Sprint(tenant, " ", entry)
		}
		ready = append(ready, entry)
	}
	return ready
}
