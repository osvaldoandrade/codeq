package task

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestCreateHints(t *testing.T) {
	t.Parallel()
	plain := context.Background()
	for i, ctx := range []context.Context{plain, WithServerAttempts(plain), WithAcceptedPriority(plain), WithSingleUseKey(plain)} {
		if got, want := [3]bool{ServerAttempts(ctx), AcceptedPriority(ctx), SingleUseKey(ctx)}, [3]bool{i == 1, i == 2, i == 3}; got != want {
			t.Errorf("create %d is marked %v, want %v", i, got, want)
		}
	}
}

func TestASpentKeyNamesItsTask(t *testing.T) {
	t.Parallel()
	if err := (&SpentKeyError{TaskID: "t-1"}).Error(); !strings.Contains(err, "t-1") {
		t.Errorf("the error says %q", err)
	}
	if err := (&SpentKeyError{}).Error(); strings.Contains(err, "the task") {
		t.Errorf("the error speaks of a task that nobody knows: %q", err)
	}
}

func TestCheckWebhook(t *testing.T) {
	t.Parallel()
	for webhook, want := range map[string]error{
		"":                                nil,
		"https://example.com/done?task=1": nil,
		"http://127.0.0.1:8080":           nil,
		"ftp://example.com":               ErrInvalidWebhook,
		"/done":                           ErrInvalidWebhook,
		"https://":                        ErrInvalidWebhook,
		"https://exa mple.com":            ErrInvalidWebhook,
	} {
		if err := CheckWebhook(webhook); !errors.Is(err, want) {
			t.Errorf("%q: %v, want %v", webhook, err, want)
		}
	}
}

func TestCheckRequested(t *testing.T) {
	t.Parallel()
	if err := CheckRequested(0, nil); err != nil {
		t.Error(err)
	}
	if err := CheckRequested(3, map[string]string{"region": "eu"}); err != nil {
		t.Error(err)
	}
	if err := CheckRequested(-1, nil); !errors.Is(err, ErrInvalidMaxDeferrals) || !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("a negative bound: %v", err)
	}
	if err := CheckRequested(0, map[string]string{"region": strings.Repeat("x", 10_000)}); !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("metadata over its limits: %v", err)
	}
}
