package suite

import (
	"net/http"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// TopicBody is the policy of a topic with a limit for its consumers.
func TopicBody(maxConsumers int) map[string]any {
	return map[string]any{fieldTiers: []int{0, 3}, fieldMaxAttempts: 5, fieldDeadLetters: "conf-dlq", "retentionSeconds": 3600, "maxConsumers": maxConsumers}
}

// ScheduleBody is a schedule whose only slot is years away, so it never
// fires while the suite runs.
func ScheduleBody(owner string) map[string]any {
	return map[string]any{"cron": "0 0 29 2 *", fieldCommand: "conf-scheduled", fieldPayload: map[string]any{"owner": owner}}
}

// GivenUp waits until the callback of the task id has been given up and returns its
// ID. token is the one of an administrator.
func (s *Suite) GivenUp(token, id string) string {
	s.T.Helper()
	var event string
	wait.Until(s.T, WakeupTimeout, "the callback of "+id+" to be given up", func() bool {
		r := s.Call(http.MethodGet, "/v1/codeq/admin/callbacks?state=failed", token, nil)
		listed, _ := r.Body["callbacks"].([]any)
		for _, one := range listed {
			if of, _ := one.(map[string]any); of["taskId"] == id {
				event, _ = of["id"].(string)
			}
		}
		return event != ""
	})
	return event
}

// TopicPath is where an administrator has a topic.
func TopicPath(name string) string { return "/v1/codeq/admin/topics/" + name }

// SubscriptionPath is where an administrator has a subscription.
func SubscriptionPath(topic, name string) string {
	return TopicPath(topic) + "/subscriptions/" + name
}

// SchedulePath is where an administrator has a schedule.
func SchedulePath(name string) string { return "/v1/codeq/admin/schedules/" + name }
