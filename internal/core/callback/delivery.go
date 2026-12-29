package callback

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// State says where a delivery is.
type State string

// The states of a delivery. One that has arrived is in none of them: it is gone.
const (
	// StatePending: it waits for its next attempt, or one is in progress.
	StatePending State = "pending"
	// StateFailed: it was given up. It stays as long as its task, and somebody
	// can ask for it to be tried again.
	StateFailed State = "failed"
)

// ErrInvalidState rejects a listing of deliveries in an unknown state.
var ErrInvalidState = domain.ErrInvalidRequest.Withf("invalid 'state' (use pending or failed)")

// ParseState returns the State named s, or ErrInvalidState.
func ParseState(s string) (State, error) {
	switch state := State(s); state {
	case StatePending, StateFailed:
		return state, nil
	default:
		return "", ErrInvalidState
	}
}

// Delivery is an event on its way to the webhook of its task. It is stored next
// to the event and written again after every attempt.
type Delivery struct {
	// ID is the ID of the event.
	ID       string `json:"id"`
	Type     Type   `json:"type"`
	TenantID string `json:"tenantId,omitempty"`
	TaskID   string `json:"taskId"`
	// TaskCreatedAt tells the task from another one that got its ID later.
	TaskCreatedAt time.Time      `json:"taskCreatedAt"`
	Command       domain.Command `json:"command"`
	// Webhook is where the event goes. It can hold credentials, so it must not
	// get into a log, a span, a metric or an error.
	Webhook string `json:"webhook"`
	// TraceParent and TraceState are the W3C trace context the callback
	// continues.
	TraceParent string    `json:"traceParent,omitempty"`
	TraceState  string    `json:"traceState,omitempty"`
	OccurredAt  time.Time `json:"occurredAt"`
	// ContentUntil is the absolute deadline of a task that had one and has ended
	// before it. The event is sent with its content until then, and without it
	// afterwards (Event.WithoutContent).
	ContentUntil time.Time `json:"contentUntil,omitzero"`
	// DueAt is when the next attempt may start, by the clock of whoever leads
	// then.
	DueAt time.Time `json:"dueAt"`
	// Attempts counts the attempts to deliver the event so far.
	Attempts int `json:"attempts,omitempty"`
	// LastAttemptAt and LastError tell of the last attempt that failed.
	LastAttemptAt time.Time `json:"lastAttemptAt,omitzero"`
	LastError     string    `json:"lastError,omitempty"`
	// RoundStartedAt and RoundAttempts are what a Policy goes by. A round
	// begins with the end of the task and with every redelivery.
	RoundStartedAt time.Time `json:"roundStartedAt"`
	RoundAttempts  int       `json:"roundAttempts,omitempty"`
}

// NewDelivery returns the delivery of event to the webhook of t, due at the
// given time.
func NewDelivery(event Event, t *domain.Task, now time.Time) Delivery {
	return Delivery{
		ID: event.ID, Type: event.Type, TenantID: t.TenantID, TaskID: t.ID, TaskCreatedAt: t.CreatedAt,
		Command: t.Command, Webhook: t.Webhook, TraceParent: t.TraceParent, TraceState: t.TraceState,
		OccurredAt: event.OccurredAt, DueAt: now.UTC(), RoundStartedAt: now.UTC(),
	}
}

// SentIn makes the callback continue the W3C trace context in which the result of
// the task was submitted, if that is a part of the trace of the task. A result
// that came with those of other tasks has the trace of its request, and the
// callback keeps the one of the task.
func (d *Delivery) SentIn(traceParent, traceState string) {
	if own := traceID(d.TraceParent); own == "" || own == traceID(traceParent) {
		d.TraceParent, d.TraceState = traceParent, traceState
	}
}

// traceID returns the trace that a W3C traceparent names,
// "00-<32 digits>-<16 digits>-<2 digits>", or "".
func traceID(traceParent string) string {
	parts := strings.Split(strings.TrimSpace(traceParent), "-")
	if len(parts) < 4 {
		return ""
	}
	return strings.ToLower(parts[1])
}

// Again returns d for a new round of attempts that begins now.
func (d Delivery) Again(now time.Time) Delivery {
	d.DueAt, d.RoundStartedAt, d.RoundAttempts = now.UTC(), now.UTC(), 0
	return d
}

// Policy says how long an event is tried.
type Policy struct {
	// MaxAttempts bounds the attempts of a round. 0 leaves that to the window.
	MaxAttempts int
	// Window is how long after the beginning of a round an attempt may start.
	Window time.Duration
}

// Late reports whether the window of the round of d is over. An attempt that is
// due then has been held up: no node led, or the receiver has more callbacks
// than it takes. It is made all the same, as the last one of the round.
func (p Policy) Late(d Delivery, now time.Time) bool {
	return now.After(d.RoundStartedAt.Add(p.Window))
}

// After returns d after an attempt that failed at the given time, and whether
// there is another one, which starts after delay. There is none when the round
// has used up its attempts, when the next one would start after the window, and
// when failure says that it would fail as well.
func (p Policy) After(d Delivery, failure *Failure, at time.Time, delay time.Duration) (Delivery, bool) {
	d.Attempts++
	d.RoundAttempts++
	d.LastAttemptAt, d.LastError = at.UTC(), failure.Reason
	d.DueAt = d.LastAttemptAt.Add(delay)
	usedUp := p.MaxAttempts > 0 && d.RoundAttempts >= p.MaxAttempts
	return d, !failure.Final && !usedUp && !p.Late(d, d.DueAt)
}

// Failure is why an attempt did not deliver an event.
type Failure struct {
	// Reason says it in words that never hold the URL of the webhook.
	Reason string
	// Answered reports that the receiver has answered, if only to refuse.
	Answered bool
	// Final reports that another attempt would fail the same way.
	Final bool
}

func (f *Failure) Error() string { return f.Reason }

// Destination returns the host and the port of a webhook. Two webhooks with the
// same destination end at the same server, however their URLs are written. A URL
// that names no host has the destination "".
func Destination(webhook string) string {
	u, err := url.Parse(strings.TrimSpace(webhook))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	switch {
	case port != "":
	case strings.EqualFold(u.Scheme, "https"):
		port = "443"
	default:
		port = "80"
	}
	return net.JoinHostPort(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), port)
}

// Sign returns what a receiver that knows secret checks a callback with: the time
// at which it was sent, in Unix seconds, and the HMAC-SHA256 of "time.body" in
// hexadecimal digits.
func Sign(secret string, at time.Time, body []byte) (timestamp, signature string) {
	timestamp = strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp + "."))
	_, _ = mac.Write(body)
	return timestamp, hex.EncodeToString(mac.Sum(nil))
}
