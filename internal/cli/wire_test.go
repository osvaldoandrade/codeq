package cli

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// What a command prints and what it says about an error comes from the wire. A backup does
// not go there: it can be larger than the memory.
func TestWhatTheWireKeeps(t *testing.T) {
	const said = `{"error":"backup_in_progress","message":"one at a time"}`
	for name, tc := range map[string]struct {
		status int
		header string
		keeps  string
	}{
		"an answer": {http.StatusOK, contentJSON, said},
		"a refusal": {http.StatusConflict, contentJSON, said},
		"a backup":  {http.StatusOK, contentTar, ""},
	} {
		w := &wire{next: roundTrip(func(r *http.Request) (*http.Response, error) {
			header := http.Header{"Content-Type": {tc.header}, "X-Request-Id": {"r-1"}}
			return &http.Response{StatusCode: tc.status, Header: header, Body: io.NopCloser(strings.NewReader(said)), Request: r}, nil
		})}
		w.begin(nil)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost:8080/", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := w.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(got) != said || w.last.body.String() != tc.keeps || w.last.status != tc.status {
			t.Errorf("%s: got %q and kept %q with the status %d (%v)", name, got, w.last.body.String(), w.last.status, err)
		}
	}
}
