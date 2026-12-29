// Package schedule owns the tenant-scoped recurring schedule: a cron rule
// that enqueues one task per slot.
package schedule

import (
	"bytes"
	"encoding/json"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	maxAttempts        = 100
	maxNameLength      = 200
	maxJitterSeconds   = 3600
	fieldCron          = "cron"
	fieldTimezone      = "timezone"
	fieldCommand       = "command"
	fieldPayload       = "payload"
	fieldPriority      = "priority"
	fieldAttempts      = "maxAttempts"
	fieldWebhook       = "webhook"
	fieldJitter        = "jitterSeconds"
	fieldCatchUpPolicy = "catchUp.policy"
	fieldCatchUpMax    = "catchUp.max"
	fieldOverlap       = "overlap"
	fieldName          = "name"
	fieldTenant        = "tenantId"
	nullPayload        = "null"
	cronTZPrefix       = "CRON_TZ="
	legacyTZPrefix     = "TZ="
	idSeparator        = "."
	slotKeyNullByte    = "\x00"
	slotKeyPrefix      = slotKeyNullByte + "schedule" + slotKeyNullByte

	// SlotKeyKept is how long the key of a slot is kept at least, counted from
	// the slot. A new rule, or a schedule that is resumed or stored again after
	// it was deleted, goes on from the time of the node that stores it. The
	// clock of that node can stand behind the one of the node that fired the
	// slot, and as long as it does not by more than this, the key is still there
	// when the slot comes up again.
	SlotKeyKept = 48 * time.Hour
)

var (
	tenantPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)
	namePattern   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

// Spec is the desired schedule, as a client writes it.
type Spec struct {
	// Cron is a standard five-field expression or a descriptor such as
	// "@hourly" or "@every 30s", evaluated in Timezone.
	Cron string `json:"cron"`
	// Timezone is an IANA name; empty means UTC.
	Timezone    string          `json:"timezone,omitempty"`
	Command     string          `json:"command"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Priority    int             `json:"priority,omitempty"`
	MaxAttempts int             `json:"maxAttempts,omitempty"`
	Webhook     string          `json:"webhook,omitempty"`
	// Paused keeps the schedule without firing; resuming starts from the
	// next slot after the resume, never catching up the paused period.
	Paused bool `json:"paused,omitempty"`
	// JitterSeconds delays the task of each slot by a random time up to it, so
	// that schedules of one slot do not run in the same second.
	JitterSeconds int `json:"jitterSeconds,omitempty"`
	// CatchUp says which missed slots still fire; nil means CatchUpOne.
	CatchUp *CatchUp `json:"catchUp,omitempty"`
	// Overlap says whether a slot fires while the task of the slot before it
	// is unfinished; empty means OverlapAllow.
	Overlap Overlap `json:"overlap,omitempty"`
}

// Schedule is a persisted schedule: its spec, identity and firing state.
type Schedule struct {
	ScheduleID string `json:"scheduleId"`
	TenantID   string `json:"tenantId"`
	Name       string `json:"name"`
	Spec       Spec   `json:"spec"`
	// Version changes only when the spec changes; firing never bumps it.
	Version int64 `json:"version"`
	// NextRunAt is the next slot to fire. It is zero while the schedule is
	// paused, and when its rule has no slot left.
	NextRunAt  time.Time  `json:"nextRunAt,omitzero"`
	LastRunAt  *time.Time `json:"lastRunAt,omitempty"`
	LastTaskID string     `json:"lastTaskId,omitempty"`
	// CatchUpRuns counts the missed slots that a catch-up under CatchUpAll has
	// gone through, and is zero outside of one. It is stored so that
	// CatchUp.Max also holds when the leader changes on the way.
	CatchUpRuns int `json:"catchUpRuns,omitempty"`
	// RecentRuns are the last MaxRecentRuns entries of the history, the latest
	// first.
	RecentRuns []Run     `json:"recentRuns,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// Page is one page of the schedules of a tenant, in the order of their names.
// NextCursor is empty on the last page; otherwise passing it back returns the next
// page.
type Page struct {
	Schedules  []Schedule `json:"schedules"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

// Expression is a parsed cron rule bound to its timezone.
type Expression interface {
	// Next returns the first slot strictly after t.
	Next(t time.Time) time.Time
}

// Parser turns a spec's cron rule and timezone into an Expression, or
// returns a *ValidationError naming the faulty field.
type Parser func(cron, timezone string) (Expression, error)

// New validates a desired spec and returns the schedule it describes, with
// its first slot computed from now (none while paused).
func New(tenantID, name string, spec Spec, parse Parser, now time.Time) (Schedule, error) {
	if err := ValidateIdentity(tenantID, name); err != nil {
		return Schedule{}, err
	}
	normalized, err := normalize(spec)
	if err != nil {
		return Schedule{}, err
	}
	expr, err := parse(normalized.Cron, normalized.Timezone)
	if err != nil {
		return Schedule{}, err
	}
	s := Schedule{
		ScheduleID: PhysicalID(tenantID, name),
		TenantID:   tenantID,
		Name:       name,
		Spec:       normalized,
		CreatedAt:  now.UTC(),
		UpdatedAt:  now.UTC(),
	}
	if !normalized.Paused {
		s.NextRunAt = expr.Next(now).UTC()
	}
	return s, nil
}

// PhysicalID is the catalog identifier. The tenant always comes from the
// authenticated request, never from the body.
func PhysicalID(tenantID, name string) string {
	return tenantID + idSeparator + name
}

// SameSpec reports semantic equality of two normalized specs.
func SameSpec(a, b Spec) bool { return reflect.DeepEqual(a, b) }

// SameTiming reports whether two specs fire on the same slots.
func SameTiming(a, b Spec) bool {
	return a.Cron == b.Cron && a.Timezone == b.Timezone && a.Paused == b.Paused
}

// SlotKey is the idempotency key of the task a schedule enqueues for one
// slot. Client keys may not contain NUL and binding keys never start with
// it, so a slot key cannot collide with either; a replay of the same slot,
// on any leader, resolves to the task already enqueued.
func SlotKey(scheduleID string, slot time.Time) string {
	return slotKeyPrefix + scheduleID + slotKeyNullByte + slot.UTC().Format(time.RFC3339)
}

// SlotOf returns the schedule and the slot of a key that SlotKey made. ok is
// false for every other key.
func SlotOf(key string) (scheduleID string, slot time.Time, ok bool) {
	rest, ok := strings.CutPrefix(key, slotKeyPrefix)
	if !ok {
		return "", time.Time{}, false
	}
	scheduleID, at, _ := strings.Cut(rest, slotKeyNullByte)
	slot, err := time.Parse(time.RFC3339, at)
	return scheduleID, slot, err == nil
}

// Past reports whether the schedule has left slot behind. It goes on with a
// later one, or it has none: it is paused, or its rule never fires again.
//
// Until then slot can be tried again, whatever its age. A record of the slot can
// fail over and over, and a schedule that starts again after an outage, or comes
// back with a backup, fires the slot it was waiting for (CatchUpOne).
func (s Schedule) Past(slot time.Time) bool {
	// The key of a slot has whole seconds.
	return s.NextRunAt.IsZero() || s.NextRunAt.Truncate(time.Second).After(slot)
}

// TaskPayload is the payload string handed to the scheduler: the spec's raw
// JSON, or JSON null when the spec has none.
func (s Spec) TaskPayload() string {
	if len(s.Payload) == 0 {
		return nullPayload
	}
	return string(s.Payload)
}

// ValidateTenant checks a tenant identifier.
func ValidateTenant(tenantID string) error {
	if !tenantPattern.MatchString(tenantID) {
		return &ValidationError{Field: fieldTenant, Message: "must match ^[a-z][a-z0-9-]{1,62}$"}
	}
	return nil
}

// ValidateIdentity checks the tenant and the schedule name.
func ValidateIdentity(tenantID, name string) error {
	if err := ValidateTenant(tenantID); err != nil {
		return err
	}
	if len(name) > maxNameLength || !namePattern.MatchString(name) {
		return &ValidationError{Field: fieldName, Message: "must be 1 to 200 lowercase letters, digits and dashes, starting and ending with a letter or a digit"}
	}
	return nil
}

func normalize(spec Spec) (Spec, error) {
	spec.Cron = strings.TrimSpace(spec.Cron)
	spec.Timezone = strings.TrimSpace(spec.Timezone)
	spec.Command = strings.TrimSpace(spec.Command)
	if err := validateRule(spec); err != nil {
		return Spec{}, err
	}
	if err := validateTask(spec); err != nil {
		return Spec{}, err
	}
	if err := validateFiring(spec); err != nil {
		return Spec{}, err
	}
	if len(spec.Payload) == 0 {
		spec.Payload = nil
	} else {
		var compact bytes.Buffer
		if err := json.Compact(&compact, spec.Payload); err != nil {
			return Spec{}, &ValidationError{Field: fieldPayload, Message: "must be valid JSON"}
		}
		spec.Payload = compact.Bytes()
	}
	return spec, nil
}

func validateRule(spec Spec) error {
	if spec.Cron == "" {
		return &ValidationError{Field: fieldCron, Message: "is required"}
	}
	if strings.HasPrefix(spec.Cron, cronTZPrefix) || strings.HasPrefix(spec.Cron, legacyTZPrefix) {
		return &ValidationError{Field: fieldCron, Message: "must not embed a timezone; use the timezone field"}
	}
	if spec.Timezone != "" {
		if _, err := time.LoadLocation(spec.Timezone); err != nil {
			return &ValidationError{Field: fieldTimezone, Message: "must be an IANA timezone name"}
		}
	}
	return nil
}

func validateTask(spec Spec) error {
	if spec.Command == "" {
		return &ValidationError{Field: fieldCommand, Message: "is required"}
	}
	if !domain.ValidCommand(domain.Command(spec.Command)) {
		return &ValidationError{Field: fieldCommand, Message: "must be 1-200 characters from [A-Za-z0-9._:@+-], starting with a letter or digit"}
	}
	if spec.Priority < 0 || spec.Priority > task.MaxPriority {
		return &ValidationError{Field: fieldPriority, Message: "must be between 0 and 9"}
	}
	if spec.MaxAttempts < 0 || spec.MaxAttempts > maxAttempts {
		return &ValidationError{Field: fieldAttempts, Message: "must be between 0 (server default) and 100"}
	}
	return validateWebhook(spec.Webhook)
}

// validateFiring checks the fields that say how the slots fire.
func validateFiring(spec Spec) error {
	if spec.JitterSeconds < 0 || spec.JitterSeconds > maxJitterSeconds {
		return &ValidationError{Field: fieldJitter, Message: "must be between 0 and 3600"}
	}
	switch spec.Overlap {
	case "", OverlapAllow, OverlapSkip:
	default:
		return &ValidationError{Field: fieldOverlap, Message: "must be allow or skip"}
	}
	if spec.CatchUp == nil {
		return nil
	}
	return spec.CatchUp.validate()
}

func validateWebhook(webhook string) error {
	if webhook == "" {
		return nil
	}
	u, err := url.Parse(webhook)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return &ValidationError{Field: fieldWebhook, Message: "must be an absolute http(s) URL"}
	}
	return nil
}
