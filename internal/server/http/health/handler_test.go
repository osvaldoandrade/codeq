package health

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/peerversion"
	"github.com/osvaldoandrade/codeq/internal/readiness"
)

// fixedProber answers every probe with the same report and counts them.
type fixedProber struct {
	report readiness.Report
	probes int
}

func (p *fixedProber) Probe(context.Context) readiness.Report {
	p.probes++
	return p.report
}

var testVersion = Version{
	Info:    buildinfo.Info{Version: "1.2.3", Commit: "0123abc", BuiltAt: "2026-12-25T10:00:00Z", GoVersion: "go1.26.12"},
	Report:  clusterversion.Report{Min: 1, Max: 4, Current: 3, ClusterID: "c-1", NodeID: "node-2"},
	Streams: peerversion.Streams{Worker: ":9091", Producer: "producers.example.com:443"},
}

// get serves one request the way the server routes it: no authentication
// middleware in front of any of the four endpoints.
func get(t *testing.T, prober Prober, target string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	handler := NewHandler(prober, func() Version { return testVersion })
	engine.GET("/livez", handler.Live)
	engine.GET("/readyz", handler.Ready)
	engine.GET("/healthz", handler.Ready)
	engine.GET("/version", handler.Version)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("GET %s: Cache-Control = %q, want no-store", target, got)
	}
	return response
}

func TestReadyAnswersTheReportOfTheNode(t *testing.T) {
	storageOK := readiness.Result{Name: "storage", Status: readiness.StatusOK}
	tests := []struct {
		name   string
		report readiness.Report
		status int
		body   string
	}{
		{
			name:   "ready",
			report: readiness.Report{Status: readiness.StatusOK, Checks: []readiness.Result{storageOK, {Name: "raft", Status: readiness.StatusOK}}},
			status: http.StatusOK,
			body:   `{"status":"ok","checks":[{"name":"storage","status":"ok"},{"name":"raft","status":"ok"}]}`,
		},
		{
			name:   "a check failed",
			report: readiness.Report{Status: readiness.StatusUnavailable, Checks: []readiness.Result{storageOK, {Name: "raft", Status: readiness.StatusFailed}}},
			status: http.StatusServiceUnavailable,
			body:   `{"checks":[{"name":"storage","status":"ok"},{"name":"raft","status":"failed"}],"error":"not_ready","message":"the node cannot serve its role now","status":"unavailable"}`,
		},
		{
			name:   "a check timed out",
			report: readiness.Report{Status: readiness.StatusUnavailable, Checks: []readiness.Result{{Name: "storage", Status: readiness.StatusTimeout}}},
			status: http.StatusServiceUnavailable,
			body:   `{"checks":[{"name":"storage","status":"timeout"}],"error":"not_ready","message":"the node cannot serve its role now","status":"unavailable"}`,
		},
		{
			name:   "draining",
			report: readiness.Report{Status: readiness.StatusDraining},
			status: http.StatusServiceUnavailable,
			body:   `{"error":"not_ready","message":"the node cannot serve its role now","status":"draining"}`,
		},
	}
	for _, tt := range tests {
		// /healthz is the same handler under the name older probes call.
		for _, path := range []string{"/readyz", "/healthz"} {
			t.Run(tt.name+" "+path, func(t *testing.T) {
				response := get(t, &fixedProber{report: tt.report}, path)
				if response.Code != tt.status || response.Body.String() != tt.body {
					t.Fatalf("GET %s = %d %s, want %d %s", path, response.Code, response.Body.String(), tt.status, tt.body)
				}
			})
		}
	}
}

// Liveness must not depend on readiness: restarting a node whose store or
// cluster is unavailable repairs nothing.
func TestLiveAnswersOKWithoutProbingTheNode(t *testing.T) {
	prober := &fixedProber{report: readiness.Report{Status: readiness.StatusUnavailable}}

	response := get(t, prober, "/livez")

	if response.Code != http.StatusOK || response.Body.String() != `{"status":"ok"}` {
		t.Fatalf("GET /livez = %d %s", response.Code, response.Body.String())
	}
	if prober.probes != 0 {
		t.Fatalf("liveness ran the readiness checks %d times", prober.probes)
	}
}

func TestVersionAnswersTheBuildTheClusterVersionsTheStreamsAndNothingElse(t *testing.T) {
	prober := &fixedProber{report: readiness.Report{Status: readiness.StatusUnavailable}}

	response := get(t, prober, "/version")

	if response.Code != http.StatusOK {
		t.Fatalf("GET /version = %d %s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %s: %v", response.Body.String(), err)
	}
	want := map[string]any{
		"version": "1.2.3", "commit": "0123abc", "builtAt": "2026-12-25T10:00:00Z", "goVersion": "go1.26.12",
		"minClusterVersion": 1.0, "maxClusterVersion": 4.0, "clusterVersion": 3.0, "clusterId": "c-1", "nodeId": "node-2",
		"workerStreamAddr": ":9091", "producerStreamAddr": "producers.example.com:443",
	}
	if len(body) != len(want) {
		t.Fatalf("body = %v, want exactly the keys of %v", body, want)
	}
	for key, value := range want {
		if body[key] != value {
			t.Errorf("body[%q] = %v, want %v", key, body[key], value)
		}
	}
	if prober.probes != 0 {
		t.Fatalf("the version request ran the readiness checks %d times", prober.probes)
	}
}
