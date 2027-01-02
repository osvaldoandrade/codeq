package ops

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/onenode"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// TestRealServersHaveTheseMetrics has a server and a cluster do what leaves a series, and compares
// what they show of each metric with metric.list: the text, the type, the labels and the buckets.
// A metric that none of them shows is in MetricsNotCompared, and no other one is.
func TestRealServersHaveTheseMetrics(t *testing.T) {
	for name := range MetricsNotCompared {
		metric{Name: name}.forget(t) // another test of this process may have made a series
	}
	known := map[string]metric{}
	for _, m := range describeAll(false) {
		known[m.Name] = m
	}
	seen := shownMetrics{}
	t.Run("one node", func(t *testing.T) { leavesSeries(t, seen) })
	t.Run("cluster", func(t *testing.T) {
		ca := pki.NewCA(t, "ca")
		files := pki.Write(t, t.TempDir(), ca.Issue(t, "localhost"), ca)
		c := startCluster(t, nodeLeads, func(cfg *config.Config) {
			cfg.TLS.Raft = config.TLSRaftConfig{Mode: config.RaftTLSStrict, TLSListenerConfig: config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key, ClientCAFile: files.CA}}
		})
		// A follower sends the request on, and the leader has to know that it still leads before it
		// says that there is no such task.
		if status, answer := c.send(nodeVotes, http.MethodPost, "/v1/codeq/tasks/t9/result", workerClaims, `{"status":"COMPLETED","result":{}}`); status != http.StatusNotFound {
			t.Errorf("a result of no task: %d %s", status, answer)
		}
		group, _ := c.nodes[nodeLeads].App.RaftGroups[0].(interface{ Snapshot() error })
		if err := group.Snapshot(); err != nil {
			t.Error(err)
		}
		for _, n := range c.nodes {
			seen.scrape(t, n.App.Engine)
		}
	})
	for name, m := range known {
		why, listed := MetricsNotCompared[name]
		switch got := seen[name]; {
		case got == nil && !listed:
			t.Errorf("no server shows %s, and MetricsNotCompared does not say so", name)
		case got != nil && listed:
			t.Errorf("a server shows %s, and MetricsNotCompared says that it takes this: %s", name, why)
		case got != nil && !got.same(m):
			t.Errorf("a server shows %+v\n  metric.list has %+v", *got, m)
		}
	}
	for _, name := range slices.Concat(sortedKeys(MetricsNotCompared), sortedKeys(seen)) {
		if _, there := known[name]; !there {
			t.Errorf("metric.list does not have %s", name)
		}
	}
	t.Logf("%d of %d metrics are compared", len(seen), len(known))
}

// forget removes the series of a metric.
func (m metric) forget(t *testing.T) {
	t.Helper()
	all := describeAll(false)
	i := slices.IndexFunc(all, func(other metric) bool { return other.Name == m.Name })
	if i < 0 {
		t.Fatalf("metric.list does not have %s", m.Name)
	}
	if strings.HasPrefix(m.Name, "codeq_raft_last_snapshot") {
		return // a collector of the node has it, and no other one
	}
	series, ok := all[i].registered().(interface{ Reset() })
	if !ok {
		t.Fatalf("%s always has a series", m.Name)
	}
	series.Reset()
}

// shownMetrics are the metrics that servers have shown.
type shownMetrics map[string]*metric

var (
	headOfMetric = regexp.MustCompile(`^# HELP (codeq_\S+) (.*)\n$`)
	typeOfMetric = regexp.MustCompile(`^# TYPE (codeq_\S+) (\S+)\n$`)
	seriesOf     = regexp.MustCompile(`^(codeq_[a-z0-9_]+)(?:\{(.*)\})? \S+\n$`)
	labelOf      = regexp.MustCompile(`([a-z_]+)="((?:[^"\\]|\\.)*)"`)
)

// scrape adds what the server shows. Every series of a metric has the same labels, and every one of
// a histogram the same buckets.
func (s shownMetrics) scrape(t *testing.T, api http.Handler) {
	t.Helper()
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET /metrics: %d %s", recorder.Code, recorder.Body)
	}
	here, buckets := shownMetrics{}, map[string][]float64{}
	var last *metric
	for line := range strings.Lines(recorder.Body.String()) {
		switch head, kind, series := headOfMetric.FindStringSubmatch(line), typeOfMetric.FindStringSubmatch(line), seriesOf.FindStringSubmatch(line); {
		case head != nil:
			last = &metric{Name: head[1], Help: strings.ReplaceAll(head[2], `\\`, `\`)}
			here[last.Name] = last
		case kind != nil:
			last.Type = kind[2]
		case series != nil:
			if !strings.HasPrefix(series[1], last.Name) {
				t.Fatalf("%q follows the head of %s", line, last.Name)
			}
			labels, of := []string{}, ""
			for _, label := range labelOf.FindAllStringSubmatch(series[2], -1) {
				if label[1] != "le" {
					labels, of = append(labels, label[1]), of+label[0]
					continue
				}
				bound, err := strconv.ParseFloat(label[2], 64)
				if err != nil {
					t.Fatal(err)
				}
				buckets[of] = append(buckets[of], bound)
			}
			if last.Labels != nil && !slices.Equal(last.Labels, labels) {
				t.Errorf("a series of %s has the labels %v, and another one %v", last.Name, labels, last.Labels)
			}
			last.Labels = labels
			if bounds := buckets[of]; bounds != nil && series[1] == last.Name+"_count" {
				last.Buckets = bounds[:len(bounds)-1] // the last one is for everything
				delete(buckets, of)
			}
		}
	}
	maps.Copy(s, here)
}

func (m *metric) same(as metric) bool {
	return m.Name == as.Name && m.Help == as.Help && m.Type == as.Type && slices.Equal(m.Labels, as.Labels) && slices.Equal(m.Buckets, as.Buckets)
}

// leavesSeries has one node do what metrics count that stay without a series until then.
func leavesSeries(t *testing.T, seen shownMetrics) {
	t.Helper()
	gone := httptest.NewServer(http.NotFoundHandler()) // takes every callback, and wants none
	t.Cleanup(gone.Close)
	ca, files := pki.NewCA(t, "ca"), t.TempDir()
	first := pki.Write(t, files, ca.Issue(t, "localhost"), ca)
	certificate := config.TLSListenerConfig{CertFile: first.Cert, KeyFile: first.Key}
	n, settings := newNode(t)
	n.runs(onenode.New(t, settings, func(cfg *config.Config) {
		cfg.Limits.MaxSchedulesPerTenant, cfg.AbsoluteIdentityBudget = 2, 1
		cfg.Webhooks.AllowedHosts = []string{"127.0.0.1"}
		cfg.Metrics.SampleIntervalSeconds = 1
		cfg.PersistenceConfig = bytes.Replace(cfg.PersistenceConfig, []byte("}"), []byte(`,"fsyncOnCommit":true}`), 1)
		cfg.TLS.WorkerStream = certificate
	}).App)
	onenode.New(t) // syncs its log in the background, which the first one does with each commit
	n.prepare()
	// #nosec G101 -- the claims of tokens that nobody signed
	const (
		operator = `{"sub":"ops","tid":"acme","role":"ADMIN","eventTypes":["*"],"scope":"codeq:operator codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"}`
		bound    = `{"sub":"codefoundry:workload:w1","tid":"acme","aud":["codeq-worker"],"scope":"codeq:claim","eventTypes":["orders"],"codeq_binding":{"uid":"u1","generation":0,"policy":"Subscribe","topicId":"acme.orders"}}`
	)
	brief := `{"command":"brief","payload":1,"expiresAt":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}`
	for _, step := range []struct {
		claims, method, path, body string
		want                       int
	}{
		{bound, "POST", "/tasks", `{}`, http.StatusForbidden},
		{operator, "POST", "/admin/schedules/nightly/run", "", http.StatusAccepted},
		{operator, "PUT", "/admin/schedules/third", `{"cron":"0 3 * * *","command":"render","payload":1}`, http.StatusTooManyRequests},
		{operator, "POST", "/tasks/t4/cancel", "", http.StatusOK},
		{strings.Replace(operator, "ops", "w1", 1), "POST", "/tasks/t1/defer", `{"delaySeconds":1}`, http.StatusOK},
		// Dead letters go to another topic.
		{operator, "PUT", "/admin/topics/last", `{"priorityTiers":[0],"maxAttempts":1,"deadLetterTopicRef":"empty"}`, http.StatusCreated},
		{operator, "POST", "/tasks", `{"taskId":"ends","command":"last","payload":1,"webhook":"` + gone.URL + `"}`, http.StatusAccepted},
		{operator, "POST", "/tasks/claim", `{"commands":["last"]}`, http.StatusOK},
		{operator, "POST", "/tasks/ends/nack", "", http.StatusOK},
		// A queue that gives out one task, and then none for a long time.
		{operator, "PUT", "/admin/topics/slow", `{"priorityTiers":[0],"maxAttempts":1,"maxDispatchPerSecond":0.001}`, http.StatusCreated},
		{operator, "POST", "/tasks", `{"command":"slow","payload":1}`, http.StatusAccepted},
		{operator, "POST", "/tasks", `{"command":"slow","payload":1}`, http.StatusAccepted},
		{operator, "POST", "/tasks/claim", `{"commands":["slow"],"leaseSeconds":1}`, http.StatusOK},
		{operator, "POST", "/tasks/claim", `{"commands":["slow"]}`, http.StatusNoContent},
		// One task of a key waits for the other.
		{operator, "POST", "/tasks", `{"command":"keyed","payload":1,"concurrencyKey":"c"}`, http.StatusAccepted},
		{operator, "POST", "/tasks", `{"command":"keyed","payload":1,"concurrencyKey":"c"}`, http.StatusAccepted},
		{operator, "POST", "/tasks/claim", `{"commands":["keyed"]}`, http.StatusOK},
		{operator, "POST", "/tasks/claim", `{"commands":["keyed"]}`, http.StatusNoContent},
		// The store takes one task of a topic whose tasks expire.
		{operator, "PUT", "/admin/topics/brief", `{"priorityTiers":[0],"maxAttempts":1,"absoluteExpiry":true,"retentionSeconds":3600}`, http.StatusCreated},
		{operator, "POST", "/tasks", brief, http.StatusAccepted},
		{operator, "POST", "/tasks", brief, http.StatusTooManyRequests},
	} {
		if status, answer := n.send(step.claims, step.method, step.path, step.body); status != step.want {
			t.Errorf("%s %s %s: %d %s, want %d", step.method, step.path, step.body, status, answer, step.want)
		}
	}
	n.limit(time.Minute)
	if status, _ := n.send(operator, "POST", "/tasks", `{"command":"render","payload":1}`); status != http.StatusTooManyRequests {
		t.Errorf("over the limit: %d", status)
	}
	n.limit(0)
	n.looksForKeys()
	pki.Write(t, files, ca.Issue(t, "localhost"), ca) // the server looks at them every few seconds
	wait.Until(t, time.Minute, "what the server does by itself", func() bool {
		seen.scrape(t, n.app.Engine)
		for _, name := range []string{"codeq_lease_expired_total", "codeq_callback_attempts_total", "codeq_webhook_deliveries_total", "codeq_queue_paused", "codeq_reaper_ticks_total", "codeq_tls_reloads_total"} {
			if seen[name] == nil {
				return false
			}
		}
		return true
	})
}

// looksForKeys has the node check tokens that a key signed which the issuer does not have.
func (n *node) looksForKeys() {
	n.t.Helper()
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"keys":[]}`)) }))
	n.t.Cleanup(issuer.Close)
	tokens, err := auth.NewValidator(auth.ProviderConfig{Type: "jwks", Config: json.RawMessage(`{"jwksUrl":` + strconv.Quote(issuer.URL) + `,"issuer":"port","audience":"port"}`)})
	n.must(err)
	token := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"port","aud":"port","iat":1792411200,"exp":4070908800}`)) + ".AA"
	for range 2 { // only the first one asks the issuer
		request := newRequest(http.MethodGet, "/v1/codeq/whoami", http.Header{"Authorization": {"Bearer " + token}}, nil)
		if answer := n.serve(request, validators{tokens, tokens}); answer.Code < http.StatusUnauthorized {
			n.t.Errorf("an unknown key: %d %s", answer.Code, answer.Body)
		}
	}
}

func (n *node) send(claims, method, path, body string) (status int, answer string) {
	both := says{Args{[]byte(claims)}.claims(0), nil, new(string)}
	recorder := n.serve(newRequest(method, "/v1/codeq"+path, http.Header{"Authorization": {"Bearer t"}}, []byte(body)), validators{both, both})
	return recorder.Code, fmt.Sprint(recorder.Body)
}
