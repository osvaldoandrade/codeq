package task

import (
	"context"
	"testing"
	"time"
)

// Each value reaches storage and changes none of the others.
func TestWhatACreateAsksForTravelsInItsContext(t *testing.T) {
	t.Parallel()
	plain := context.Background()
	deadline := time.Date(2030, 1, 2, 3, 4, 5, 0, time.FixedZone("", 3600))
	type values struct {
		key, owner, parent, state string
		limit, maxDeferrals       int
		expiresAt                 time.Time
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		want values
	}{
		"nothing":       {plain, values{}},
		"concurrency":   {WithConcurrency(plain, "account-7", 2), values{key: "account-7", limit: 2}},
		"a limit alone": {WithConcurrency(plain, "", 2), values{limit: 2}},
		"maxDeferrals":  {WithMaxDeferrals(plain, 3), values{maxDeferrals: 3}},
		"a deadline":    {WithExpiry(plain, deadline), values{expiresAt: deadline.UTC()}},
		"metadata":      {WithMetadata(plain, map[string]string{"owner": "billing"}), values{owner: "billing"}},
		"a trace":       {WithTraceContext(plain, "parent", "state"), values{parent: "parent", state: "state"}},
		"all of them": {
			WithConcurrency(WithMaxDeferrals(WithExpiry(WithMetadata(WithTraceContext(plain, "parent", ""), map[string]string{"owner": "billing"}), deadline), 3), "account-7", 0),
			values{key: "account-7", maxDeferrals: 3, expiresAt: deadline.UTC(), owner: "billing", parent: "parent"},
		},
	} {
		got := values{maxDeferrals: RequestedMaxDeferrals(tc.ctx), expiresAt: RequestedExpiry(tc.ctx), owner: RequestedMetadata(tc.ctx)["owner"]}
		got.key, got.limit = RequestedConcurrency(tc.ctx)
		got.parent, got.state = TraceContext(tc.ctx)
		if got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// Most creates ask for none of this, and each value would make every lookup in the
// context a little longer.
func TestACreateThatAsksForNothingKeepsItsContext(t *testing.T) {
	t.Parallel()
	plain := context.Background()
	for name, ctx := range map[string]context.Context{
		"no concurrency":                     WithConcurrency(plain, "", 0),
		"maxDeferrals 0":                     WithMaxDeferrals(plain, 0),
		"no metadata":                        WithMetadata(plain, nil),
		"metadata without an entry":          WithMetadata(plain, map[string]string{}),
		"a traceState without a traceParent": WithTraceContext(plain, "", "vendor=value"),
	} {
		if ctx != plain {
			t.Errorf("%s: the create got another context", name)
		}
	}
}
