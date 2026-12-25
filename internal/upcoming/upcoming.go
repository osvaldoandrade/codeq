// Package upcoming finds the requests that this release accepts and v0.6.0
// will refuse, because they go over a limit v0.6.0 introduces (ADR 0017), and
// tells the operator about them before the upgrade. It refuses nothing itself.
// v0.6.0 enforces the limits in its place.
package upcoming

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The limits of v0.6.0, at the defaults it announces.
const (
	// MaxBodyBytes is the largest body of a create or of a result.
	MaxBodyBytes = 1 << 20
	// MaxBatchItems is how many creates, or results, one batch may carry.
	// HTTP has this limit and the next one today; the streams have neither.
	MaxBatchItems = 100
	// MaxBatchClaims is how many tasks one claim may ask for.
	MaxBatchClaims = 10
	// MaxDelaySeconds is how far ahead delaySeconds and runAt may put a task:
	// 30 days.
	MaxDelaySeconds = 30 * 24 * 60 * 60
	// MaxLeaseSeconds is the longest lease a claim or a heartbeat may ask
	// for: 12 hours.
	MaxLeaseSeconds = 12 * 60 * 60

	commandRule = "1 to 200 characters of [A-Za-z0-9._:@+-], starting with a letter or a digit"
)

// The kinds of refusal, one for each limit. They are the values of the label
// of codeq_upcoming_refusal_total.
const (
	KindBody    = "body"
	KindBatch   = "batch"
	KindDelay   = "delay"
	KindLease   = "lease"
	KindCommand = "command"
)

// Refusal is one reason v0.6.0 will refuse a request. The checks below return
// the zero Refusal for a request v0.6.0 accepts.
type Refusal struct {
	Kind string
	// Value is what the request asks for and Limit is what v0.6.0 accepts,
	// as text for the log line.
	Value, Limit string
}

// BodyTooLarge checks the size of a create or of a result, in bytes. All the
// tasks or results of one batch count together.
func BodyTooLarge(n int64) Refusal {
	return over(KindBody, n, MaxBodyBytes, " bytes")
}

// BatchTooLarge checks how many items one message of a stream carries or asks
// for against limit, MaxBatchItems or MaxBatchClaims.
func BatchTooLarge(n, limit int) Refusal {
	return over(KindBatch, int64(n), int64(limit), " items")
}

// DelayTooLong checks how far ahead a create puts its task. runAt is zero when
// the create has none.
func DelayTooLong(delaySeconds int, runAt time.Time) Refusal {
	ahead := int64(delaySeconds)
	if !runAt.IsZero() {
		ahead = max(ahead, int64(math.Ceil(time.Until(runAt).Seconds())))
	}
	return over(KindDelay, ahead, MaxDelaySeconds, " seconds")
}

// LeaseTooLong checks the lease a claim or a heartbeat asks for.
func LeaseTooLong(leaseSeconds int) Refusal {
	return over(KindLease, int64(leaseSeconds), MaxLeaseSeconds, " seconds")
}

// CommandInvalid checks the command a task or a schedule is created with: in
// v0.6.0 it follows the rule of task IDs. A blank command is not reported,
// because this release refuses it already.
func CommandInvalid(cmd domain.Command) Refusal {
	name := string(cmd)
	if domain.ValidTaskID(name) || strings.TrimSpace(name) == "" {
		return Refusal{}
	}
	return Refusal{Kind: KindCommand, Value: loggedCommand(name), Limit: commandRule}
}

// over returns the refusal of a value above its limit.
func over(kind string, value, limit int64, unit string) Refusal {
	if value <= limit {
		return Refusal{}
	}
	return Refusal{Kind: kind, Value: strconv.FormatInt(value, 10) + unit, Limit: strconv.FormatInt(limit, 10) + unit}
}

// maxLoggedCommand bounds the client-chosen name in a log line.
const maxLoggedCommand = 128

// loggedCommand shortens a long name and keeps its length, which is the
// reason v0.6.0 refuses a name of allowed characters.
func loggedCommand(name string) string {
	if len(name) <= maxLoggedCommand {
		return name
	}
	return name[:maxLoggedCommand] + "... (" + strconv.Itoa(len(name)) + " bytes)"
}
