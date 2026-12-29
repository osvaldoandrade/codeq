package server

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The webhook-policy e2e tests run the production router with the
// webhooks.* settings and hold it to the outbound policy: a destination the
// operator does not allow is refused with 400 when a task or a schedule names
// it, and is not called even when its URL was accepted.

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
func (s *bindingSuite) completeE2E(command, id string) {
	s.t.Helper()
	worker := s.workerToken(isoTenantA, "worker-1")
	claimed := s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}})
	s.expect(claimed, http.StatusOK, "", "claim")
	if claimed.body[keyID] != id {
		s.t.Fatalf("claimed %v, want %s", claimed.body[keyID], id)
	}
	done := s.call(http.MethodPost, pathTasks+"/"+id+"/result", worker, map[string]any{keyStatus: statusCompleted, keyResult: okResult})
	s.expect(done, http.StatusOK, "", "result")
}

// failedCallbacks returns how many result callbacks for command have failed. The
// servers of a test process share the counter, so a test looks at the difference
// that it makes.
func (s *bindingSuite) failedCallbacks(command string) float64 {
	s.t.Helper()
	return metric.Scrape(s.t, s.base).Total("codeq_webhook_deliveries_total",
		map[string]string{"command": command, "kind": "task_result", "outcome": "failure"})
}

func (s *bindingSuite) expectRefused(r apiResult, label string) {
	s.t.Helper()
	s.expect(r, http.StatusBadRequest, "invalid_request", label)
	if text, _ := r.body["message"].(string); !strings.HasPrefix(text, refusedPrefix) {
		s.t.Fatalf("%s: %s; want a message that starts with %q", label, r.raw, refusedPrefix)
	}
}

// TestWebhookPrivateNetworksAllowedE2E: with an explicit
// webhooks.denyPrivateNetworks: false every http(s) destination is accepted
// and called, a loopback one included.
func TestWebhookPrivateNetworksAllowedE2E(t *testing.T) {
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Webhooks = localReceivers() })
	hook := newHookReceiver(t)
	const command = "iso-hook-allowed"
	r := s.call(http.MethodPost, pathTasks, s.producerToken(isoTenantA), map[string]any{keyCommand: command, keyPayload: 1, keyWebhook: hook.url})
	s.expect(r, http.StatusAccepted, "", "create with a loopback webhook")
	id, _ := r.body[keyID].(string)
	s.completeE2E(command, id)
	wait.Until(t, wait.DefaultTimeout, "the result callback", func() bool { return hook.hits.Load() == 1 })
}

// TestWebhookPrivateNetworksDeniedE2E: without a webhooks block a private
// address is refused wherever a client can name a destination, and a name that
// only resolves to one is not called.
func TestWebhookPrivateNetworksDeniedE2E(t *testing.T) {
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Webhooks = config.WebhooksConfig{} })
	hook := newHookReceiver(t)
	producer, admin := s.producerToken(isoTenantA), s.adminToken(isoTenantA)
	const command = "iso-hook-denied"
	create := func(webhook string) map[string]any {
		return map[string]any{keyCommand: command, keyPayload: 1, keyWebhook: webhook}
	}

	// Written as an address, the destination is refused when it is named.
	s.expectRefused(s.call(http.MethodPost, pathTasks, producer, create(hook.url)), "task webhook")
	s.expectRefused(s.call(http.MethodPost, pathTasks, producer, create("http://169.254.169.254/latest/meta-data")), "link-local task webhook")
	batch := s.call(http.MethodPost, pathTasksBatch, producer, map[string]any{keyTasks: []any{create(hook.url), create("")}})
	s.expect(batch, http.StatusOK, "", "batch")
	results, _ := batch.body[keyResults].([]any)
	if len(results) != 2 {
		t.Fatalf("batch results: %s", batch.raw)
	}
	first, _ := results[0].(map[string]any)
	second, _ := results[1].(map[string]any)
	if text, _ := first["message"].(string); first["error"] != "invalid_request" || !strings.HasPrefix(text, refusedPrefix) || first[keyTask] != nil || second[keyTask] == nil {
		t.Fatalf("batch: %s; want the first item refused and the second created", batch.raw)
	}
	ack := s.streamCreateTask(producer, &producerv1.CreateTask{Seq: 1, Command: command, Payload: []byte(`1`), Webhook: hook.url})
	if why := ack.GetRefusal(); ack.Ok || why.GetCode() != "invalid_request" || !strings.HasPrefix(why.GetMessage(), refusedPrefix) {
		t.Fatalf("stream create with a loopback webhook: %v", ack)
	}
	schedule := s.call(http.MethodPut, pathAdmin+"/schedules/iso-hook", admin, map[string]any{"cron": "@yearly", keyCommand: command, keyWebhook: hook.url})
	s.expectRefused(schedule, "schedule webhook")
	if schedule.body["field"] != keyWebhook {
		t.Fatalf("schedule refusal does not name the field: %s", schedule.raw)
	}
	s.expect(s.call(http.MethodGet, pathAdmin+"/schedules/iso-hook", admin, nil), http.StatusNotFound, "", "refused schedule was not stored")

	// A name says nothing about where it leads, so the URL is accepted. The
	// connection is what gets refused: the listener is never reached.
	r := s.call(http.MethodPost, pathTasks, producer, create(hook.under(t, "localhost")))
	s.expect(r, http.StatusAccepted, "", "create with a webhook by name")
	id, _ := r.body[keyID].(string)
	// The batch item above is ahead of this task in the queue.
	other, _ := second[keyTask].(map[string]any)
	otherID, _ := other[keyID].(string)
	failed := s.failedCallbacks(command)
	s.completeE2E(command, otherID)
	s.completeE2E(command, id)
	wait.Until(t, wait.DefaultTimeout, "the refused result callback to be dropped", func() bool {
		return s.failedCallbacks(command) == failed+1
	})
	if hook.hits.Load() != 0 {
		t.Fatalf("%d requests reached a destination on the loopback interface", hook.hits.Load())
	}

	// A public address and a public name are still accepted.
	for _, webhook := range []string{"https://hooks.example.com/a", "http://93.184.216.34/hook"} {
		s.expect(s.call(http.MethodPost, pathTasks, producer, map[string]any{keyCommand: "iso-hook-public", keyPayload: 1, keyWebhook: webhook}), http.StatusAccepted, "", "create with "+webhook)
	}
}

// TestWebhookAllowedHostsE2E: with webhooks.allowedHosts only a named host is
// accepted, and naming a host is how an internal receiver stays reachable
// while private networks are denied.
func TestWebhookAllowedHostsE2E(t *testing.T) {
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		deny := true
		cfg.Webhooks.DenyPrivateNetworks = &deny
		cfg.Webhooks.AllowedHosts = []string{"127.0.0.1", "*.hooks.example.com"}
		cfg.Webhooks.AllowedSchemes = []string{"http"}
	})
	hook := newHookReceiver(t)
	producer := s.producerToken(isoTenantA)
	const command = "iso-hook-named"
	create := func(webhook string) apiResult {
		return s.call(http.MethodPost, pathTasks, producer, map[string]any{keyCommand: command, keyPayload: 1, keyWebhook: webhook})
	}

	for name, webhook := range map[string]string{
		"a host that is not named":        hook.under(t, "localhost"),
		"a public host that is not named": "http://example.org/hook",
		"the domain of a suffix entry":    "http://hooks.example.com/hook",
		"a scheme that is not allowed":    "https://a.hooks.example.com/hook",
	} {
		s.expectRefused(create(webhook), name)
	}
	s.expect(create("http://a.hooks.example.com/hook"), http.StatusAccepted, "", "a host under a named suffix")

	// The named loopback address is accepted and called. The task created
	// just above is ahead of it in the queue.
	r := create(hook.url)
	s.expect(r, http.StatusAccepted, "", "a named internal receiver")
	id, _ := r.body[keyID].(string)
	worker := s.workerToken(isoTenantA, "worker-1")
	s.expect(s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}}), http.StatusOK, "", "claim the first task")
	s.completeE2E(command, id)
	wait.Until(t, wait.DefaultTimeout, "the result callback to the named receiver", func() bool { return hook.hits.Load() == 1 })
}
