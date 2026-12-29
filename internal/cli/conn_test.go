package cli

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

// A node of a cluster was up to 105 ms behind the leader when this was measured. A command
// that comes right after another one, as in a script, goes by what that one has changed.
func TestACommandRightAfterAnother(t *testing.T) {
	const behind = 105 * time.Millisecond
	for line, tc := range map[string]struct{ stdin, want string }{
		"schedule pause nightly":  {"", "[OK] Schedule paused: nightly\n"},
		"schedule resume nightly": {"", "[OK] Schedule resumed: nightly\n"},
		"topic apply orders -f -": {"{priorityTiers: [0], maxAttempts: 3}", "[OK] Topic orders unchanged, version 2\n"},
		"apply -f -":              {"{kind: Topic, name: orders, spec: {priorityTiers: [0], maxAttempts: 3}}", "[OK] Topic orders unchanged, version 2\n"},
	} {
		t.Run(line, func(t *testing.T) {
			withoutSettings(t)
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				before := &node{replies: replies(t, `404 {"error":"not_found","message":"there is none"}`)}
				after := &node{replies: replies(t, `200 {"spec":{"cron":"0 3 * * *","command":"SYNC"},"version":2}`)}
				server := roundTrip(func(r *http.Request) (*http.Response, error) {
					if time.Since(began) <= behind {
						return before.RoundTrip(r)
					}
					return after.RoundTrip(r)
				})
				if done := (shell{node: server, stdin: tc.stdin}).codeq(t, line); done.stdout != tc.want {
					t.Errorf("%+v, want %q", done, tc.want)
				}
			})
		})
	}
}
