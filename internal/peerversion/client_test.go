package peerversion

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

const askedNode = "node-2"

// ask serves one answer on GET /version and returns what the client makes of it.
func ask(t *testing.T, status int, body string) (clusterversion.Report, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/version" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	// A base URL may end in a slash.
	return New(at(map[string]string{askedNode: srv.URL + "/"}), nil).Report(context.Background(), askedNode)
}

func at(addrs map[string]string) func(string) string {
	return func(node string) string { return addrs[node] }
}

func TestReportReadsTheAnswerOfThePeer(t *testing.T) {
	got, err := ask(t, http.StatusOK, `{"version":"0.7.0","minClusterVersion":1,"maxClusterVersion":4,"clusterVersion":3,"pinnedClusterVersion":3,"clusterId":"c-1","nodeId":"node-2"}`)
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	if got.Min != 1 || got.Max != 4 || got.Current != 3 || got.Pin == nil || *got.Pin != 3 || got.ClusterID != "c-1" || got.NodeID != askedNode {
		t.Fatalf("report = %+v", got)
	}
}

// v0.5.x serves no /version and v0.6.x reports its build only. Both run at
// cluster version 0.
func TestAnOlderReleaseSupportsVersionZero(t *testing.T) {
	answers := map[string]struct {
		status int
		body   string
	}{
		"no such route": {http.StatusNotFound, "404 page not found"},
		"a build only":  {http.StatusOK, `{"version":"0.6.0","commit":"abc","builtAt":"","goVersion":"go1.26"}`},
	}
	for name, a := range answers {
		if got, err := ask(t, a.status, a.body); err != nil || !reflect.DeepEqual(got, clusterversion.Report{}) {
			t.Errorf("%s: %+v, %v; want the zero report", name, got, err)
		}
	}
}

func TestAnAnswerThatSaysNothingIsAnError(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusFound, http.StatusNoContent} {
		_, err := ask(t, status, "")
		var unexpected *StatusError
		if !errors.As(err, &unexpected) || unexpected.Status != status || !strings.Contains(err.Error(), "/version answered") {
			t.Errorf("status %d: %v, want a StatusError", status, err)
		}
	}
	if _, err := ask(t, http.StatusOK, "<html>"); err == nil || !strings.Contains(err.Error(), "read its version from") {
		t.Errorf("a page instead of JSON: %v", err)
	}
}

// The address of a node may be that of a load balancer. Its answers come from
// any node, so they must not count for the one that was asked.
func TestTheAnswerOfAnotherNodeDoesNotCount(t *testing.T) {
	_, err := ask(t, http.StatusOK, `{"maxClusterVersion":4,"nodeId":"node-1"}`)
	var wrong *WrongNodeError
	if !errors.As(err, &wrong) || wrong.Asked != askedNode || wrong.Answered != "node-1" || !strings.Contains(err.Error(), "was answered by node-1") {
		t.Fatalf("error = %v, want a WrongNodeError", err)
	}
}

// A node that is about to join is asked by its address, before anybody knows
// whether it is the one that was meant.
func TestAtAsksWhoeverAnswers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"minClusterVersion":2,"maxClusterVersion":3,"nodeId":"node-9"}`))
	}))
	defer srv.Close()
	c := New(func(string) string { t.Error("asked for the address of a node"); return "" }, nil)
	if got, err := c.At(context.Background(), srv.URL); err != nil || got.NodeID != "node-9" || got.Max != 3 {
		t.Fatalf("At = %+v, %v", got, err)
	}
}

func TestAPeerIsReadyWhenReadyzSaysSo(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable, http.StatusNotFound, http.StatusFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/readyz" {
				t.Errorf("request = %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(status)
		}))
		err := New(at(map[string]string{askedNode: srv.URL + "/"}), nil).Ready(context.Background(), askedNode)
		srv.Close()
		var refused *StatusError
		if status == http.StatusOK {
			if err != nil {
				t.Errorf("a node that is ready: %v", err)
			}
		} else if !errors.As(err, &refused) || refused.Status != status || !strings.Contains(err.Error(), "/readyz answered") {
			t.Errorf("status %d: %v, want a StatusError", status, err)
		}
	}
}

func TestAPeerThatCannotBeAsked(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	c := New(at(map[string]string{"down": down.URL, "malformed": "http://bad host"}), nil)
	var missing *NoAddressError
	if _, err := c.Report(context.Background(), "unknown"); !errors.As(err, &missing) || !strings.Contains(err.Error(), "no address for unknown") {
		t.Errorf("a node without an address: %v", err)
	}
	for _, node := range []string{"down", "malformed"} {
		if _, err := c.Report(context.Background(), node); err == nil || !strings.Contains(err.Error(), "ask for its version") {
			t.Errorf("%s: %v", node, err)
		}
		if err := c.Ready(context.Background(), node); err == nil || !strings.Contains(err.Error(), "ask whether it is ready") {
			t.Errorf("%s: %v", node, err)
		}
	}
	if err := c.Ready(context.Background(), "unknown"); !errors.As(err, &missing) {
		t.Errorf("a node without an address: %v", err)
	}
}
