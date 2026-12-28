// Package ending says to a client why the server ends its stream.
//
// The client gets a gRPC status, and in its details a Refusal, as in the answers on
// the stream: an error code of docs/errors.md, a text and the time to wait.
package ending

import (
	"errors"
	"math"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Error ends a stream. The handler of the stream makes the status out of it with
// Status.
type Error struct {
	Code   codes.Code
	Reason *domain.Error
	// Text is the message of the status when it is not the one of Reason.
	Text string
}

func (e *Error) Error() string { return e.Reason.Error() }

// Because returns the Error with these two.
func Because(code codes.Code, reason *domain.Error) error { return &Error{Code: code, Reason: reason} }

// Status returns what the handler of a stream has to return for err. For an Error
// it is a status with a detail that refusal makes of the reason, in the type of the
// package of the stream. When the reason passes by itself there is a RetryInfo too,
// which the libraries of gRPC know. Any other err is returned as it is.
func Status[R protoadapt.MessageV1](err error, refusal func(*domain.Error) R) error {
	var end *Error
	if !errors.As(err, &end) {
		return err
	}
	text := end.Text
	if text == "" {
		text = end.Reason.Message
	}
	details := []protoadapt.MessageV1{refusal(end.Reason)}
	if wait, passes := domain.RetryAfter(end.Reason); passes {
		details = append(details, &errdetails.RetryInfo{RetryDelay: durationpb.New(wait)})
	}
	st := status.New(end.Code, text)
	if detailed, err := st.WithDetails(details...); err == nil {
		st = detailed
	}
	return st.Err()
}

// Token returns the error that ends a stream whose token was refused with err.
// route names the stream in the metric of the refused bindings. The text of a
// validator never leaves the server: it can name what is behind it.
func Token(err error, route string) error {
	switch {
	case errors.Is(err, authclaims.ErrStreamNotAllowed):
		code := domain.ErrRouteNotAllowed.Code
		metrics.BindingScopeDeniedTotal.WithLabelValues(code, route).Inc()
		// The message of this status is the code (ADR 0003).
		return &Error{codes.PermissionDenied, domain.ErrRouteNotAllowed.Withf("a binding-scoped token opens no stream"), code}
	case errors.Is(err, authclaims.ErrTopicControllerNotAllowed):
		return Because(codes.PermissionDenied, domain.ErrForbidden.Withf("%s", authclaims.ErrTopicControllerNotAllowed))
	}
	retry, unavailable := auth.RetryAfter(err)
	if !unavailable {
		return Because(codes.Unauthenticated, domain.ErrUnauthorized.Withf("invalid token"))
	}
	reason := domain.ErrAuthUnavailable.Withf("authentication temporarily unavailable")
	reason.RetryAfter = time.Duration(math.Ceil(retry.Seconds())) * time.Second // as in the header Retry-After
	return Because(codes.Unavailable, reason)
}
