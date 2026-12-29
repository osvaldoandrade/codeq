package ending_test

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/ending"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func refusalOf(e *domain.Error) *workerv1.Refusal {
	return &workerv1.Refusal{Code: e.Code, Message: e.Message, RetryAfter: durationpb.New(e.RetryAfter)}
}

// end is what a client reads out of the status that a stream has ended with.
type end struct {
	code    codes.Code
	text    string
	refusal *workerv1.Refusal
	// waits are the delays of its RetryInfos.
	waits []time.Duration
}

func endOf(t *testing.T, err error) end {
	t.Helper()
	st, isStatus := status.FromError(ending.Status(err, refusalOf))
	if !isStatus {
		t.Fatalf("a stream would end with %v, which is no status", err)
	}
	got := end{code: st.Code(), text: st.Message()}
	for _, detail := range st.Details() {
		switch d := detail.(type) {
		case *workerv1.Refusal:
			got.refusal = d
		case *errdetails.RetryInfo:
			got.waits = append(got.waits, d.GetRetryDelay().AsDuration())
		default:
			t.Fatalf("a detail of the type %T: %v", detail, detail)
		}
	}
	return got
}

// TestARefusedTokenEndsTheStreamWithItsCode: the client learns the code of the HTTP
// API, and never what a validator wrote.
func TestARefusedTokenEndsTheStreamWithItsCode(t *testing.T) {
	t.Parallel()
	const secret = "dial tcp http://tikti.internal/jwks: secret detail"
	for name, tc := range map[string]struct {
		err  error
		ends codes.Code
		text string // the message of the status
		code *domain.Error
	}{
		"not valid":           {fmt.Errorf("%w: %s", auth.ErrInvalidToken, secret), codes.Unauthenticated, "invalid token", domain.ErrUnauthorized},
		"refused for nothing": {errors.New(secret), codes.Unauthenticated, "invalid token", domain.ErrUnauthorized},
		"not checked":         {fmt.Errorf("%s: %w", secret, &auth.UnavailableError{RetryAfter: 7 * time.Second}), codes.Unavailable, "authentication temporarily unavailable", domain.ErrAuthUnavailable},
		"of a binding":        {authclaims.ErrStreamNotAllowed, codes.PermissionDenied, "route_not_allowed", domain.ErrRouteNotAllowed},
		"of a controller":     {authclaims.ErrTopicControllerNotAllowed, codes.PermissionDenied, "a topic-controller token opens no stream", domain.ErrForbidden},
	} {
		got := endOf(t, ending.Token(tc.err, "a_stream_of_this_test"))
		if got.code != tc.ends || got.text != tc.text || got.refusal.GetCode() != tc.code.Code {
			t.Errorf("a token that is %s ended the stream with %s %q and the code %q, want %s %q and %q",
				name, got.code, got.text, got.refusal.GetCode(), tc.ends, tc.text, tc.code.Code)
		}
		if said := got.refusal.GetMessage(); said == "" || strings.Contains(said, "secret") {
			t.Errorf("a token that is %s was refused with the text %q", name, said)
		}
	}
}

// Review P3-7: a stream client gets the same retry delay an HTTP client reads
// from Retry-After. gRPC libraries find it as a google.rpc.RetryInfo detail.
func TestATokenThatCannotBeCheckedNowNamesTheWait(t *testing.T) {
	t.Parallel()
	for retry, want := range map[time.Duration]time.Duration{
		7 * time.Second:         7 * time.Second,
		1500 * time.Millisecond: 2 * time.Second,
		0:                       time.Second,
	} {
		got := endOf(t, ending.Token(&auth.UnavailableError{RetryAfter: retry}, ""))
		if !slices.Equal(got.waits, []time.Duration{want}) || got.refusal.GetRetryAfter().AsDuration() != want {
			t.Errorf("a validator that asked for %s gave %v and %s, want %s", retry, got.waits, got.refusal.GetRetryAfter().AsDuration(), want)
		}
	}
	if got := endOf(t, ending.Token(auth.ErrInvalidToken, "")); len(got.waits) != 0 {
		t.Errorf("a refused token invites to come back after %v", got.waits)
	}
}

func TestAnErrorThatIsNotAnEndingIsReturnedAsItIs(t *testing.T) {
	t.Parallel()
	broken := status.Error(codes.ResourceExhausted, "the message is too large")
	for _, err := range []error{nil, io.ErrUnexpectedEOF, broken} {
		if got := ending.Status(err, refusalOf); !errors.Is(got, err) {
			t.Errorf("%v became %v", err, got)
		}
	}
	// One that is wrapped still ends the stream with its reason.
	wrapped := fmt.Errorf("the handshake: %w", ending.Because(codes.FailedPrecondition, domain.ErrInvalidRequest))
	if got := endOf(t, wrapped); got.code != codes.FailedPrecondition || got.text != domain.ErrInvalidRequest.Message || got.refusal.GetCode() != domain.ErrInvalidRequest.Code {
		t.Errorf("a wrapped ending gave %+v", got)
	}
}
