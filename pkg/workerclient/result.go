package workerclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Result is what a Handler returns: one of Completed, Failed, FailedWith,
// Cancelled, Nack, NackWithBackoff and Defer. The zero Result is a mistake in the
// handler. It gives the task back as NackWithBackoff does, with a reason that says
// so.
type Result struct {
	kind         resultKind
	body         any
	reason       string
	delaySeconds int
}

// resultKind tells the ways apart in which a handler can end its work on a task.
type resultKind int

const (
	resultMissing resultKind = iota
	resultCompleted
	resultFailed
	resultCancelled
	resultNacked
	resultNackedWithBackoff
	resultDeferred
)

// Completed ends a task that is done. body becomes its result, and the producer
// reads it. It has to encode to a JSON object: a struct, a map with string keys, or
// a json.RawMessage with an object in it. nil means that there is no result.
//
// The server cannot store anything else, and nothing over its limits.maxBodyBytes.
// The task ends as with Failed then, with a reason that says so: the next delivery
// would do the work again and fail the same way.
func Completed(body any) Result { return Result{kind: resultCompleted, body: body} }

// Failed ends a task as failed, whatever its attempts: no retry can help it. It
// goes to the dead-letter queue, from where an administrator can requeue it. For a
// run that may succeed the next time return NackWithBackoff.
func Failed(reason string) Result { return Result{kind: resultFailed, reason: reason} }

// FailedWith is Failed with a result, for a producer that wants to know more than
// the reason. body follows the rules of Completed.
func FailedWith(reason string, body any) Result {
	return Result{kind: resultFailed, reason: reason, body: body}
}

// Cancelled ends a task that the handler stopped because somebody had asked to
// cancel it: the cause of its context is ErrCancelRequested. For any other task it
// is a mistake in the handler, and the task goes back as with NackWithBackoff.
func Cancelled() Result { return Result{kind: resultCancelled} }

// Nack gives back a task whose run failed. It can be claimed again after
// delaySeconds. The delivery counts, and after the last one, Task.MaxAttempts, the
// task goes to the dead-letter queue with reason as its error. A negative delay
// means none.
func Nack(delaySeconds int, reason string) Result {
	return Result{kind: resultNacked, delaySeconds: max(delaySeconds, 0), reason: reason}
}

// NackWithBackoff is Nack with the delay left to the server, which computes it from
// the retry policy of the topic and Task.Attempts.
func NackWithBackoff(reason string) Result {
	return Result{kind: resultNackedWithBackoff, reason: reason}
}

// Defer gives back a task that the handler did not run, for example because the
// process has no room for it. It can be claimed again after delaySeconds, and the
// delivery does not count. After Task.MaxDeferrals of them a Defer counts as a Nack
// does. reason is kept in the attempt log of the task. A negative delay means none.
func Defer(delaySeconds int, reason string) Result {
	return Result{kind: resultDeferred, delaySeconds: max(delaySeconds, 0), reason: reason}
}

// Abandon is Defer without a delay and without a reason.
//
// Deprecated: Defer(0, "") does the same. v1.0.0 removes Abandon.
func Abandon() Result { return Defer(0, "") }

// outcome is what the server is told about a task.
type outcome struct {
	kind resultKind
	// body is a JSON object, or nil.
	body         []byte
	reason       string
	delaySeconds int
}

const (
	// maxReason is how long a reason can be, in bytes. A longer one is cut, so that
	// no error text of a handler is refused for its length.
	maxReason = 64 << 10

	missingReason = "the handler gave no reason"
)

var errMissingResult = errors.New("the handler returned no result, but the zero value of workerclient.Result")

// outcome returns what the server is told, and an error when that is not what the
// handler has returned.
func (r Result) outcome() (outcome, error) {
	o := outcome{kind: r.kind, reason: shortened(r.reason), delaySeconds: r.delaySeconds}
	switch r.kind {
	case resultMissing:
		return outcome{kind: resultNackedWithBackoff, reason: errMissingResult.Error()}, errMissingResult
	case resultCompleted, resultFailed:
		body, err := encodeObject(r.body)
		if err != nil {
			return o.withoutBody(err), err
		}
		o.body = body
	case resultCancelled, resultNacked, resultNackedWithBackoff, resultDeferred:
	}
	if o.kind == resultFailed && o.reason == "" {
		o.reason = missingReason // the server wants one
	}
	return o, nil
}

// withoutBody is the outcome of a task whose result the server cannot store.
func (o outcome) withoutBody(why error) outcome {
	reason := "the result was not stored: " + why.Error()
	if o.reason != "" {
		reason = o.reason + "; " + reason
	}
	return outcome{kind: resultFailed, reason: shortened(reason)}
}

// instead returns what to tell the server about a task when it has refused o with
// err, and false when there is nothing else to say.
func (o outcome) instead(err error) (outcome, bool) {
	switch {
	case o.body != nil && (errors.Is(err, domain.ErrPayloadTooLarge) || errors.Is(err, domain.ErrInvalidRequest)):
		return o.withoutBody(err), true
	case o.kind == resultCancelled && errors.Is(err, domain.ErrCancelNotRequested):
		return outcome{kind: resultNackedWithBackoff, reason: "the handler returned Cancelled: " + err.Error()}, true
	default:
		return o, false
	}
}

// failed reports whether the span of the run that ended so is that of a failure.
func (o outcome) failed() bool {
	return o.kind == resultFailed || o.kind == resultNacked || o.kind == resultNackedWithBackoff
}

// encodeObject returns v as a JSON object, and nil for a v that is nothing.
func encodeObject(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	body, err := json.Marshal(v)
	switch {
	case err != nil:
		return nil, fmt.Errorf("it cannot be encoded: %w", err)
	case bytes.Equal(body, []byte("null")): // a nil map or pointer
		return nil, nil
	case body[0] != '{':
		return nil, fmt.Errorf("it is not a JSON object but a %T", v)
	}
	return body, nil
}

// shortened returns a reason as the server takes it. The text of an error can be long, and
// can have bytes in it that are no text.
func shortened(reason string) string {
	reason = strings.ToValidUTF8(reason, "\uFFFD")
	if len(reason) <= maxReason {
		return reason
	}
	return strings.ToValidUTF8(reason[:maxReason], "")
}
