package tasks

import (
	"net/http"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// queueWithDeadlines makes command a queue of the static tokens whose tasks have an
// expiresAt, and returns one for a task.
func queueWithDeadlines(s *suite.Suite, command string) string {
	s.T.Helper()
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1, "deadLetterTopicRef": command + "-dlq", "retentionSeconds": 3600, "absoluteExpiry": true}
	s.Expect(s.Call(http.MethodPut, "/v1/codeq/admin/topics/"+command, suite.StaticProducer, policy), http.StatusCreated, "", "a queue with deadlines")
	return time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339Nano)
}
