package suite

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// ScheduleRecord is a schedule as the API answers it.
type ScheduleRecord struct {
	Name       string                    `json:"name"`
	Version    int64                     `json:"version"`
	Spec       adminclient.ScheduleSpec  `json:"spec"`
	NextRunAt  time.Time                 `json:"nextRunAt"`
	LastRunAt  time.Time                 `json:"lastRunAt"`
	LastTaskID string                    `json:"lastTaskId"`
	RecentRuns []adminclient.ScheduleRun `json:"recentRuns"`
}

// Outcomes writes the history as its outcomes, the latest first.
func (r ScheduleRecord) Outcomes() string {
	texts := make([]string, len(r.RecentRuns))
	for i, run := range r.RecentRuns {
		texts[i] = run.Outcome
	}
	return strings.Join(texts, " ")
}

// PutSchedule creates or changes a schedule.
func (s *Suite) PutSchedule(name string, spec map[string]any) ScheduleRecord {
	s.T.Helper()
	r := s.Call(http.MethodPut, "/v1/codeq/admin/schedules/"+name, StaticProducer, spec)
	if r.Status != http.StatusCreated && r.Status != http.StatusOK {
		s.T.Fatalf("store schedule %s: %d %s", name, r.Status, r.Raw)
	}
	return s.DecodeSchedule(r)
}

// GetSchedule reads a schedule.
func (s *Suite) GetSchedule(name string) ScheduleRecord {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/admin/schedules/"+name, StaticProducer, nil)
	s.Expect(r, http.StatusOK, "", "read schedule "+name)
	return s.DecodeSchedule(r)
}

// DecodeSchedule reads a schedule out of an answer.
func (s *Suite) DecodeSchedule(r Answered) ScheduleRecord {
	s.T.Helper()
	var record ScheduleRecord
	if err := json.Unmarshal([]byte(r.Raw), &record); err != nil {
		s.T.Fatalf("schedule %s: %v", r.Raw, err)
	}
	return record
}

// RunSchedule lets a schedule create its task now.
func (s *Suite) RunSchedule(name string) Answered {
	s.T.Helper()
	return s.Call(http.MethodPost, "/v1/codeq/admin/schedules/"+name+"/run", StaticProducer, nil)
}

// Queued counts the tasks of a command that wait for a worker.
func (s *Suite) Queued(command string) (ready, delayed int) {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command, StaticProducer, nil)
	s.Expect(r, http.StatusOK, "", "queue stats of "+command)
	readyCount, _ := r.Body["ready"].(float64)
	delayedCount, _ := r.Body["delayed"].(float64)
	return int(readyCount), int(delayedCount)
}

// AbsoluteTopic gives the topic a policy by which each of its tasks needs an
// expiresAt.
func (s *Suite) AbsoluteTopic(name string) {
	s.T.Helper()
	r := s.Call(http.MethodPut, "/v1/codeq/admin/topics/"+name, StaticProducer, map[string]any{
		fieldTiers: []int{0}, fieldMaxAttempts: 5, fieldDeadLetters: name + "-dlq", "retentionSeconds": 3600, "absoluteExpiry": true,
	})
	s.Expect(r, http.StatusCreated, "", "create the topic "+name)
}
