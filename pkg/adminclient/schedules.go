package adminclient

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	schedulesPath = "/v1/codeq/admin/schedules"
	schedulePath  = schedulesPath + "/{name}"
)

// ScheduleSpec says when a schedule fires and which task it creates then. Cron and
// Command are required.
type ScheduleSpec struct {
	// Cron is an expression with five fields, or a descriptor such as "@hourly" or
	// "@every 30s".
	Cron string `json:"cron"`
	// Timezone is an IANA name. Empty means UTC.
	Timezone string `json:"timezone,omitempty"`
	Command  string `json:"command"`
	// Payload is the JSON value that the handler gets. Empty means null.
	Payload     json.RawMessage `json:"payload,omitempty"`
	Priority    int             `json:"priority,omitempty"`
	MaxAttempts int             `json:"maxAttempts,omitempty"`
	Webhook     string          `json:"webhook,omitempty"`
	// Paused keeps the schedule without firing it.
	Paused bool `json:"paused,omitempty"`
	// JitterSeconds delays the task of each slot by a random time up to it.
	JitterSeconds int `json:"jitterSeconds,omitempty"`
	// CatchUp says which missed slots still fire. Without it that is the first one.
	CatchUp *CatchUp `json:"catchUp,omitempty"`
	// Overlap says what happens to a slot while the task of the slot before it is
	// not finished: allow, the default, or skip.
	Overlap string `json:"overlap,omitempty"`
}

// CatchUp says what a schedule does about the slots it missed.
type CatchUp struct {
	// Policy is none, one or all.
	Policy string `json:"policy"`
	// Max bounds how many missed slots the policy all goes through. 0 means 10.
	Max int `json:"max,omitempty"`
}

// Schedule is a schedule as the server stores it.
type Schedule struct {
	ID       string       `json:"scheduleId"`
	TenantID string       `json:"tenantId"`
	Name     string       `json:"name"`
	Spec     ScheduleSpec `json:"spec"`
	// Version begins at 1 and goes up with every change of the spec.
	Version int64 `json:"version"`
	// NextRunAt is the next slot. It is nil while the schedule is paused, and when its
	// rule has no slot left.
	NextRunAt *time.Time `json:"nextRunAt,omitempty"`
	// LastRunAt is the last slot that fired, and LastTaskID its task.
	LastRunAt  *time.Time `json:"lastRunAt,omitempty"`
	LastTaskID string     `json:"lastTaskId,omitempty"`
	// CatchUpRuns is how many missed slots the schedule has gone through so far,
	// while it catches up under the policy all. 0 otherwise.
	CatchUpRuns int `json:"catchUpRuns,omitempty"`
	// RecentRuns are the last runs, the latest first. Only GetSchedule and
	// PutSchedule return them.
	RecentRuns []ScheduleRun `json:"recentRuns,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
	UpdatedAt  time.Time     `json:"updatedAt"`
}

// ScheduleRun is what became of one slot.
type ScheduleRun struct {
	// Slot is when the schedule was to fire. It is nil for RunSchedule.
	Slot *time.Time `json:"slot,omitempty"`
	// FiredAt is when the task was created, and TaskID which one that is. FiredAt is
	// nil when there is none.
	FiredAt *time.Time `json:"firedAt,omitempty"`
	TaskID  string     `json:"taskId,omitempty"`
	// Outcome is fired, skipped_overlap, missed, refused or manual.
	Outcome string `json:"outcome"`
	// Error says why the server refused to create the task.
	Error string `json:"error,omitempty"`
}

// ScheduleQuery selects a page of the schedules.
type ScheduleQuery struct {
	Limit  int
	Cursor string
}

// SchedulePage is one page of schedules. NextCursor is empty on the last one.
type SchedulePage struct {
	Schedules  []*Schedule `json:"schedules"`
	NextCursor string      `json:"nextCursor,omitempty"`
}

// PutSchedule creates a schedule or replaces its spec, all of it.
func (c *Client) PutSchedule(ctx context.Context, name string, spec ScheduleSpec) (*Schedule, error) {
	return fetch[Schedule](ctx, c, request(http.MethodPut, schedulePath, name).with(spec))
}

// GetSchedule returns a schedule, or domain.ErrNotFound.
func (c *Client) GetSchedule(ctx context.Context, name string) (*Schedule, error) {
	return fetch[Schedule](ctx, c, request(http.MethodGet, schedulePath, name))
}

// DeleteSchedule removes a schedule. The tasks it has created stay. A schedule that
// does not exist is no error.
func (c *Client) DeleteSchedule(ctx context.Context, name string) error {
	return c.do(ctx, request(http.MethodDelete, schedulePath, name), nil)
}

// ListSchedules returns one page of the schedules in the order of their names, without
// their RecentRuns.
func (c *Client) ListSchedules(ctx context.Context, q ScheduleQuery) (*SchedulePage, error) {
	return fetch[SchedulePage](ctx, c, request(http.MethodGet, schedulesPath).page(q.Limit, q.Cursor))
}

// Schedules walks over all schedules in the order of their names, without their
// RecentRuns.
func (c *Client) Schedules(ctx context.Context, q ScheduleQuery) iter.Seq2[*Schedule, error] {
	return walk(q.Cursor, func(cursor string) ([]*Schedule, string, error) {
		at := q
		at.Cursor = cursor
		page, err := c.ListSchedules(ctx, at)
		if err != nil {
			return nil, "", err
		}
		return page.Schedules, page.NextCursor, nil
	})
}

// RunSchedule creates a task of a schedule now, next to its slots, and returns it. That
// also works while the schedule is paused.
//
// Every run creates one, so the client does not send the request again when its outcome
// is unknown. Look for the task in Schedule.RecentRuns then, before you call it again.
func (c *Client) RunSchedule(ctx context.Context, name string) (*domain.Task, error) {
	r := request(http.MethodPost, schedulePath+"/run", name)
	r.once = true
	return fetch[domain.Task](ctx, c, r)
}
