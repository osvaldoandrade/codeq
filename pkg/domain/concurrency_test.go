package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateConcurrency(t *testing.T) {
	for name, tc := range map[string]struct {
		key   string
		limit int
		want  error
	}{
		"nothing":            {},
		"a key":              {key: "account-7"},
		"a key and a limit":  {key: "fn:resize@v2", limit: 20},
		"the highest limit":  {key: "k", limit: 10_000},
		"the longest key":    {key: strings.Repeat("k", 128)},
		"a longer key":       {key: strings.Repeat("k", 129), want: ErrInvalidConcurrencyKey},
		"a slash in the key": {key: "a/b", want: ErrInvalidConcurrencyKey},
		"a dash in front":    {key: "-a", want: ErrInvalidConcurrencyKey},
		"a limit alone":      {limit: 1, want: ErrConcurrencyLimitWithoutKey},
		"a negative limit":   {key: "k", limit: -1, want: ErrInvalidConcurrencyLimit},
		"too high a limit":   {key: "k", limit: 10_001, want: ErrInvalidConcurrencyLimit},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateConcurrency(tc.key, tc.limit)
			if !errors.Is(err, tc.want) || (err == nil) != (tc.want == nil) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err != nil && !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("%v has not the code of an invalid request", err)
			}
		})
	}
}

func TestConcurrencyTravelsWithTheCreate(t *testing.T) {
	ctx := t.Context()
	if WithConcurrency(ctx, "", 0) != ctx {
		t.Error("a create without a key got another context")
	}
	if key, limit := RequestedConcurrency(ctx); key != "" || limit != 0 {
		t.Errorf("nothing was requested, got %q and %d", key, limit)
	}
	if key, limit := RequestedConcurrency(WithConcurrency(ctx, "account-7", 2)); key != "account-7" || limit != 2 {
		t.Errorf("got %q and %d", key, limit)
	}
}
