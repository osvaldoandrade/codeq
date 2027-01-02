package callbacks

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
)

const refusedPrefix = "destination not allowed: "

// hookReceiver is a callback destination that counts what it receives.
type hookReceiver struct {
	url  string
	hits atomic.Int64
}

func newHookReceiver(t *testing.T) *hookReceiver {
	t.Helper()
	h := &hookReceiver{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		h.hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	h.url = server.URL
	return h
}

// under returns the receiver's URL with host in place of its address. host
// must lead to the loopback interface the receiver listens on.
func (h *hookReceiver) under(t *testing.T, host string) string {
	t.Helper()
	u, err := url.Parse(h.url)
	if err != nil {
		t.Fatal(err)
	}
	return "http://" + net.JoinHostPort(host, u.Port()) + "/hook"
}

// completeE2E claims the one ready task of command as a worker of tenant A
// and completes it, which makes the server send its result callback.
func completeE2E(s *suite.Suite, command, id string) {
	s.T.Helper()
	worker := s.WorkerToken("tenant-a", "worker-1")
	claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}})
	s.Expect(claimed, http.StatusOK, "", "claim")
	if claimed.Body["id"] != id {
		s.T.Fatalf("claimed %v, want %s", claimed.Body["id"], id)
	}
	done := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", worker, map[string]any{"status": "COMPLETED", "result": suite.OkResult})
	s.Expect(done, http.StatusOK, "", "result")
}

// failedCallbacks returns how many result callbacks for command have failed. The
// servers of a test process share the counter, so a test looks at the difference
// that it makes.
func failedCallbacks(s *suite.Suite, command string) float64 {
	s.T.Helper()
	return metric.Scrape(s.T, s.Base).Total("codeq_webhook_deliveries_total",
		map[string]string{"command": command, "kind": "task_result", "outcome": "failure"})
}

func expectRefused(s *suite.Suite, r suite.ApiResult, label string) {
	s.T.Helper()
	s.Expect(r, http.StatusBadRequest, "invalid_request", label)
	if text, _ := r.Body["message"].(string); !strings.HasPrefix(text, refusedPrefix) {
		s.T.Fatalf("%s: %s; want a message that starts with %q", label, r.Raw, refusedPrefix)
	}
}

// TestWebhookPrivateNetworksAllowedE2E: with an explicit
// webhooks.denyPrivateNetworks: false every http(s) destination is accepted
// and called, a loopback one included.
func TestWebhookPrivateNetworksAllowedE2E(t *testing.T) {
	t.Parallel()
	s := suite.With(t, func(cfg *node.Settings) { cfg.Webhooks = suite.LocalReceivers() })
	hook := newHookReceiver(t)
	const command = "iso-hook-allowed"
	r := s.Call(http.MethodPost, "/v1/codeq/tasks", s.ProducerToken("tenant-a"), map[string]any{"command": command, "payload": 1, "webhook": hook.url})
	s.Expect(r, http.StatusAccepted, "", "create with a loopback webhook")
	id, _ := r.Body["id"].(string)
	completeE2E(s, command, id)
	wait.Until(t, wait.DefaultTimeout, "the result callback", func() bool { return hook.hits.Load() == 1 })
}

// TestWebhookPrivateNetworksDeniedE2E: without a webhooks block a private
// address is refused wherever a client can name a destination, and a name that
// only resolves to one is not called.
func TestWebhookPrivateNetworksDeniedE2E(t *testing.T) {
	t.Parallel()
	s := suite.With(t, func(cfg *node.Settings) { cfg.Webhooks = node.WebhookSettings{} })
	hook := newHookReceiver(t)
	producer, admin := s.ProducerToken("tenant-a"), s.AdminToken("tenant-a")
	const command = "iso-hook-denied"
	create := func(webhook string) map[string]any {
		return map[string]any{"command": command, "payload": 1, "webhook": webhook}
	}

	// Written as an address, the destination is refused when it is named.
	expectRefused(s, s.Call(http.MethodPost, "/v1/codeq/tasks", producer, create(hook.url)), "task webhook")
	expectRefused(s, s.Call(http.MethodPost, "/v1/codeq/tasks", producer, create("http://169.254.169.254/latest/meta-data")), "link-local task webhook")
	batch := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", producer, map[string]any{"tasks": []any{create(hook.url), create("")}})
	s.Expect(batch, http.StatusOK, "", "batch")
	results, _ := batch.Body["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("batch results: %s", batch.Raw)
	}
	first, _ := results[0].(map[string]any)
	second, _ := results[1].(map[string]any)
	if text, _ := first["message"].(string); first["error"] != "invalid_request" || !strings.HasPrefix(text, refusedPrefix) || first["task"] != nil || second["task"] == nil {
		t.Fatalf("batch: %s; want the first item refused and the second created", batch.Raw)
	}
	ack := s.StreamCreateTask(producer, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`), Webhook: hook.url})
	if why := ack.GetRefusal(); ack.Ok || why.GetCode() != "invalid_request" || !strings.HasPrefix(why.GetMessage(), refusedPrefix) {
		t.Fatalf("stream create with a loopback webhook: %v", ack)
	}
	schedule := s.Call(http.MethodPut, "/v1/codeq/admin/schedules/iso-hook", admin, map[string]any{"cron": "@yearly", "command": command, "webhook": hook.url})
	expectRefused(s, schedule, "schedule webhook")
	if schedule.Body["field"] != "webhook" {
		t.Fatalf("schedule refusal does not name the field: %s", schedule.Raw)
	}
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/schedules/iso-hook", admin, nil), http.StatusNotFound, "", "refused schedule was not stored")

	// A name says nothing about where it leads, so the URL is accepted. The
	// connection is what gets refused: the listener is never reached.
	r := s.Call(http.MethodPost, "/v1/codeq/tasks", producer, create(hook.under(t, "localhost")))
	s.Expect(r, http.StatusAccepted, "", "create with a webhook by name")
	id, _ := r.Body["id"].(string)
	// The batch item above is ahead of this task in the queue.
	other, _ := second["task"].(map[string]any)
	otherID, _ := other["id"].(string)
	failed := failedCallbacks(s, command)
	completeE2E(s, command, otherID)
	completeE2E(s, command, id)
	wait.Until(t, wait.DefaultTimeout, "the refused result callback to be dropped", func() bool {
		return failedCallbacks(s, command) == failed+1
	})
	if hook.hits.Load() != 0 {
		t.Fatalf("%d requests reached a destination on the loopback interface", hook.hits.Load())
	}

	// A public address and a public name are still accepted.
	for _, webhook := range []string{"https://hooks.example.com/a", "http://93.184.216.34/hook"} {
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", producer, map[string]any{"command": "iso-hook-public", "payload": 1, "webhook": webhook}), http.StatusAccepted, "", "create with "+webhook)
	}
}

// TestWebhookAllowedHostsE2E: with webhooks.allowedHosts only a named host is
// accepted, and naming a host is how an internal receiver stays reachable
// while private networks are denied.
func TestWebhookAllowedHostsE2E(t *testing.T) {
	t.Parallel()
	s := suite.With(t, func(cfg *node.Settings) {
		deny := true
		cfg.Webhooks.DenyPrivateNetworks = &deny
		cfg.Webhooks.AllowedHosts = []string{"127.0.0.1", "*.hooks.example.com"}
		cfg.Webhooks.AllowedSchemes = []string{"http"}
	})
	hook := newHookReceiver(t)
	producer := s.ProducerToken("tenant-a")
	const command = "iso-hook-named"
	create := func(webhook string) suite.ApiResult {
		return s.Call(http.MethodPost, "/v1/codeq/tasks", producer, map[string]any{"command": command, "payload": 1, "webhook": webhook})
	}

	for name, webhook := range map[string]string{
		"a host that is not named":        hook.under(t, "localhost"),
		"a public host that is not named": "http://example.org/hook",
		"the domain of a suffix entry":    "http://hooks.example.com/hook",
		"a scheme that is not allowed":    "https://a.hooks.example.com/hook",
	} {
		expectRefused(s, create(webhook), name)
	}
	s.Expect(create("http://a.hooks.example.com/hook"), http.StatusAccepted, "", "a host under a named suffix")

	// The named loopback address is accepted and called. The task created
	// just above is ahead of it in the queue.
	r := create(hook.url)
	s.Expect(r, http.StatusAccepted, "", "a named internal receiver")
	id, _ := r.Body["id"].(string)
	worker := s.WorkerToken("tenant-a", "worker-1")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}}), http.StatusOK, "", "claim the first task")
	completeE2E(s, command, id)
	wait.Until(t, wait.DefaultTimeout, "the result callback to the named receiver", func() bool { return hook.hits.Load() == 1 })
}
