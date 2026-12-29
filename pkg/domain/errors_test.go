package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestErrorIsMatchesByCode(t *testing.T) {
	fromTheWire := &Error{Code: "task_not_found", Message: "text of another release"}
	wrapped := fmt.Errorf("read task: %w", ErrTaskNotFound)
	for name, err := range map[string]error{
		"the value of the code":     ErrTaskNotFound,
		"with a message of its own": ErrTaskNotFound.Withf("no task %q", "t-1"),
		"decoded from an answer":    fromTheWire,
		"wrapped":                   wrapped,
		"joined":                    errors.Join(errors.New("cleanup"), wrapped),
	} {
		if !errors.Is(err, ErrTaskNotFound) {
			t.Errorf("%s: errors.Is(%v, ErrTaskNotFound) = false", name, err)
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInternal) {
			t.Errorf("%s: %v matches another code", name, err)
		}
	}
}

// TestErrorIsKeepsPreparedErrorsApart: many failures share invalid_request.
// Each of them is an invalid request, and none of them is another one.
func TestErrorIsKeepsPreparedErrorsApart(t *testing.T) {
	if !errors.Is(ErrInvalidCursor, ErrInvalidRequest) {
		t.Error("ErrInvalidCursor is not an invalid request")
	}
	if !errors.Is(fmt.Errorf("list: %w", ErrInvalidCursor), ErrInvalidCursor) {
		t.Error("a wrapped ErrInvalidCursor does not match itself")
	}
	if errors.Is(ErrInvalidCursor, ErrInvalidListLimit) || errors.Is(ErrInvalidRequest, ErrInvalidCursor) {
		t.Error("ErrInvalidCursor matches an invalid request of another kind")
	}
	if errors.Is(ErrInvalidCursor, errors.New("invalid 'cursor'")) {
		t.Error("an Error matches an error that is none")
	}
}

func TestErrorTextCarriesTheCode(t *testing.T) {
	for err, want := range map[*Error]string{
		ErrTaskNotFound: "task_not_found: no such task",
		ErrInvalidRequest.Withf("count must be at most %d", 10): "invalid_request: count must be at most 10",
		{Code: "future_code"}: "future_code",
	} {
		if err.Error() != want {
			t.Errorf("Error() = %q, want %q", err.Error(), want)
		}
	}
}

func TestAsErrorAndCodeOf(t *testing.T) {
	disk := errors.New("open /var/lib/codeq: input/output error")
	for _, tc := range []struct {
		name string
		err  error
		want *Error
		code string
	}{
		{"nil", nil, nil, ""},
		{"a typed error", ErrTaskNotInDLQ, ErrTaskNotInDLQ, "task_not_in_dlq"},
		{"wrapped twice", fmt.Errorf("a: %w", fmt.Errorf("b: %w", ErrNotLeaseOwner)), ErrNotLeaseOwner, "not_lease_owner"},
		{"any other error", disk, ErrInternal, "internal"},
		{"joined with another error", errors.Join(disk, ErrStorageCapacity), ErrStorageCapacity, "storage_capacity"},
		{"unknown outcome, then nothing written", errors.Join(ErrOutcomeUnknown, ErrLeaderUnavailable), ErrOutcomeUnknown, "outcome_unknown"},
		{"nothing written, then unknown outcome", errors.Join(ErrLeaderUnavailable, fmt.Errorf("commit: %w", ErrOutcomeUnknown)), ErrOutcomeUnknown, "outcome_unknown"},
	} {
		if got := AsError(tc.err); got != tc.want {
			t.Errorf("%s: AsError = %v, want %v", tc.name, got, tc.want)
		}
		if got := CodeOf(tc.err); got != tc.code {
			t.Errorf("%s: CodeOf = %q, want %q", tc.name, got, tc.code)
		}
	}
	if text := AsError(disk).Error(); strings.Contains(text, "/var/lib") {
		t.Errorf("the text of an internal error reached the client: %q", text)
	}
}

// TestErrorIsTheResponseBody holds the wire form: a string code under
// "error", as clients read it before the codes were stable, and "message".
func TestErrorIsTheResponseBody(t *testing.T) {
	// The time to wait and the ID of the request come in headers and stay out of the body.
	body, err := json.Marshal(&Error{Code: ErrTaskNotFound.Code, Message: ErrTaskNotFound.Message, RetryAfter: time.Second, RequestID: "req-1"})
	if err != nil || string(body) != `{"error":"task_not_found","message":"no such task"}` {
		t.Fatalf("body %s, %v", body, err)
	}
	var got Error
	if err := json.Unmarshal([]byte(`{"error":"rate_limited","message":"slow down","scope":"producer"}`), &got); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(&got, ErrRateLimited) || got.Message != "slow down" {
		t.Fatalf("decoded %+v", got)
	}
}

func TestErrorCodesAreUniqueStableNames(t *testing.T) {
	codes := ErrorCodes()
	if len(codes) == 0 {
		t.Fatal("no codes")
	}
	shape := regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`)
	seen := map[string]bool{}
	for i, code := range codes {
		if !shape.MatchString(code) {
			t.Errorf("code %q is not snake_case", code)
		}
		if seen[code] {
			t.Errorf("code %q is declared twice", code)
		}
		seen[code] = true
		if perCode[i].Message == "" || strings.HasSuffix(perCode[i].Message, ".") {
			t.Errorf("code %q: message %q", code, perCode[i].Message)
		}
	}
	// The list handed out is a copy.
	codes[0] = "changed"
	if ErrorCodes()[0] == "changed" {
		t.Error("a caller can change the list of codes")
	}
	// Codes that clients matched before v0.6.0 keep their spelling.
	for _, code := range []string{
		"idempotency_conflict", "task_id_conflict", "task_not_in_dlq", "task_in_progress", "task_expired",
		"storage_capacity", "absolute_expiry_capacity", "leader_unavailable", "leader_forward_timeout",
		"leader_forward_interrupted", "binding_scope_denied", "route_not_allowed", "event_type_not_allowed",
		"webhook_not_allowed", "batch_refused",
	} {
		if !seen[code] {
			t.Errorf("code %q is gone", code)
		}
	}
}

func TestTaskIDsAndCommandsShareOneRule(t *testing.T) {
	valid := []string{"a", "7", "GENERATE_MASTER", "tenant.topic", "ws-1:job@7+x", strings.Repeat("a", 200)}
	invalid := []string{"", " ", "a b", " a", "a\n", "a/b", "/a", "-a", ".a", "_a", "ação", "a\x00b", strings.Repeat("a", 201)}
	for _, name := range valid {
		if !ValidTaskID(name) || !ValidCommand(Command(name)) {
			t.Errorf("%q: task ID %v, command %v; want both valid", name, ValidTaskID(name), ValidCommand(Command(name)))
		}
	}
	for _, name := range invalid {
		if ValidTaskID(name) || ValidCommand(Command(name)) {
			t.Errorf("%q: task ID %v, command %v; want both refused", name, ValidTaskID(name), ValidCommand(Command(name)))
		}
	}
}

// The error type costs nothing while requests succeed: the checks that
// return one of its values allocate nothing.
func TestSuccessPathDoesNotAllocate(t *testing.T) {
	command := Command("GENERATE_MASTER")
	check := func() error {
		if !ValidCommand(command) {
			return ErrInvalidCommand
		}
		return nil
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if check() != nil {
			t.Fatal("refused")
		}
	}); allocs != 0 {
		t.Fatalf("%v allocations per check, want none", allocs)
	}
}
