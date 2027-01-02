package leader

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	fwdBatchPath   = "/v1/codeq/tasks/batch"
	fwdBatchResult = "/v1/codeq/tasks/batch/results"
	fwdOtherTopic  = "other-topic"
)

func TestLeaderForward_FollowerWritesBatchesAndClaims(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(30 * time.Second)
	f := c.Others(leader)

	t.Run("single writes", func(t *testing.T) {
		c.T = t
		id := c.Create(f[0], "dev-token", "GENERATE_MASTER")
		c.Expect(c.Call(leader, http.MethodGet, "/v1/codeq/tasks/"+id, "dev-token", nil, nil), http.StatusOK, "", "leader has task")
		r := c.Claim(f[0], "dev-token", 0)
		c.Expect(r, http.StatusOK, "", "claim via follower")
		if r.Body["id"] != id {
			t.Fatalf("claimed %v, want %s", r.Body["id"], id)
		}
		taskPath := "/v1/codeq/tasks/" + id
		c.Expect(c.Call(f[0], http.MethodPost, taskPath+"/heartbeat", "dev-token", map[string]any{"extendSeconds": 30}, nil), http.StatusOK, "", "heartbeat")
		c.Expect(c.Call(f[1], http.MethodPost, taskPath+"/nack", "dev-token", map[string]any{"delaySeconds": 0}, nil), http.StatusOK, "", "nack")
		c.Expect(c.Claim(f[1], "dev-token", 5), http.StatusOK, "", "re-claim after nack backoff")
		c.Expect(c.Call(f[1], http.MethodPost, taskPath+"/abandon", "dev-token", nil, nil), http.StatusOK, "", "abandon")
		c.Expect(c.Claim(f[0], "dev-token", 0), http.StatusOK, "", "claim again")
		c.Expect(c.Call(f[0], http.MethodPost, taskPath+"/result", "dev-token", map[string]any{"status": "COMPLETED", "result": suite.OkResult}, nil), http.StatusOK, "", "result")
		c.Expect(c.Call(leader, http.MethodGet, taskPath+"/result", "dev-token", nil, nil), http.StatusOK, "", "leader has result")
	})

	t.Run("batches", func(t *testing.T) {
		c.T = t
		items := make([]any, 0, 3)
		for i := range 3 {
			items = append(items, map[string]any{"command": "GENERATE_MASTER", "payload": i})
		}
		r := c.Call(f[0], http.MethodPost, fwdBatchPath, "dev-token", map[string]any{"tasks": items}, nil)
		c.Expect(r, http.StatusOK, "", "batch create via follower")
		for _, it := range suite.BatchItems(t, r, "batch create") {
			if it["error"] != nil || it["task"] == nil {
				t.Fatalf("batch create item failed through follower: %s", r.Raw)
			}
		}
		r = c.Call(f[1], http.MethodPost, "/v1/codeq/tasks/claim/batch", "dev-token", map[string]any{"commands": []string{"GENERATE_MASTER"}, "count": 3, "leaseSeconds": 60}, nil)
		c.Expect(r, http.StatusOK, "", "batch claim via follower")
		tasks, _ := r.Body["tasks"].([]any)
		if len(tasks) != 3 || r.Body["error"] != nil {
			t.Fatalf("batch claim through follower: %s", r.Raw)
		}
		results := make([]any, 0, len(tasks))
		for _, v := range tasks {
			results = append(results, map[string]any{"taskId": v.(map[string]any)["id"], "status": "COMPLETED", "result": suite.OkResult})
		}
		r = c.Call(f[0], http.MethodPost, fwdBatchResult, "dev-token", map[string]any{"results": results}, nil)
		c.Expect(r, http.StatusOK, "", "batch results via follower")
		for _, it := range suite.BatchItems(t, r, "batch results") {
			if it["error"] != nil {
				t.Fatalf("batch result item failed through follower: %s", r.Raw)
			}
		}
	})

	t.Run("long-poll claim", func(t *testing.T) {
		c.T = t
		done := make(chan suite.FwdResp, 1)
		start := time.Now()
		go func() { done <- c.Claim(f[0], "dev-token", 5) }()
		time.Sleep(600 * time.Millisecond)
		id := c.Create(f[1], "dev-token", "GENERATE_MASTER")
		r := <-done
		c.Expect(r, http.StatusOK, "", "long-poll claim via follower")
		if r.Body["id"] != id || time.Since(start) >= 5*time.Second {
			t.Fatalf("long-poll returned %v after %s, want %s promptly", r.Body["id"], time.Since(start), id)
		}
		c.Expect(c.Call(f[0], http.MethodPost, "/v1/codeq/tasks/"+id+"/result", "dev-token", map[string]any{"status": "COMPLETED", "result": suite.OkResult}, nil), http.StatusOK, "", "complete")
	})

	t.Run("loop prevention and authentication", func(t *testing.T) {
		c.T = t
		forwarded := map[string]string{"X-CodeQ-Forwarded": "1"}
		body := map[string]any{"command": "GENERATE_MASTER", "payload": 1}
		for _, path := range []string{"/v1/codeq/tasks", fwdBatchPath, "/v1/codeq/tasks/claim"} {
			c.Expect(c.Call(f[0], http.MethodPost, path, "dev-token", body, forwarded), http.StatusServiceUnavailable, "leader_unavailable", "re-forward "+path)
		}
		c.Expect(c.Call(leader, http.MethodPost, "/v1/codeq/tasks", "dev-token", body, forwarded), http.StatusAccepted, "", "header on leader")
		c.Expect(c.Call(leader, http.MethodPost, "/v1/codeq/tasks", "wrong", body, forwarded), http.StatusUnauthorized, "", "header carries no authority")
		c.Expect(c.Call(f[0], http.MethodPost, "/v1/codeq/tasks", "wrong", body, nil), http.StatusUnauthorized, "", "follower authenticates first")
		c.Expect(c.Call(f[0], http.MethodPost, "/v1/codeq/tasks", "", body, nil), http.StatusUnauthorized, "", "no token")
	})

	// Every node applies limits.maxBodyBytes itself, before it looks for the
	// leader: a follower refuses what the leader refuses, in the same words,
	// and forwards nothing.
	t.Run("body limit", func(t *testing.T) {
		c.T = t
		limit := int64(1 << 20)
		task := func(pad string) any { return map[string]any{"command": "GENERATE_MASTER", "payload": pad} }
		result := func(pad string) any {
			return map[string]any{"taskId": "t-1", "status": "COMPLETED", "result": map[string]any{"pad": pad}}
		}
		for path, build := range map[string]func(string) any{
			"/v1/codeq/tasks":            task,
			fwdBatchPath:                 func(pad string) any { return map[string]any{"tasks": []any{task(pad)}} },
			"/v1/codeq/tasks/t-1/result": result,
			fwdBatchResult:               func(pad string) any { return map[string]any{"results": []any{result(pad)}} },
		} {
			over := []byte(suite.Sized(t, limit+1, build))
			onLeader := c.Call(leader, http.MethodPost, path, "dev-token", over, nil)
			c.Expect(onLeader, http.StatusRequestEntityTooLarge, "payload_too_large", "leader "+path)
			for _, node := range f {
				onFollower := c.Call(node, http.MethodPost, path, "dev-token", over, nil)
				if onFollower.Status != onLeader.Status || onFollower.Raw != onLeader.Raw {
					t.Fatalf("%s: follower %d %s, leader %d %s", path, onFollower.Status, onFollower.Raw, onLeader.Status, onLeader.Raw)
				}
			}
		}
		// A client that does not announce the size gets the same answer.
		for _, node := range []int{leader, f[0]} {
			req, _ := http.NewRequest(http.MethodPost, c.Nodes[node].URL()+"/v1/codeq/tasks", struct{ io.Reader }{bytes.NewReader(suite.Sized(t, limit+1, task))})
			req.Header.Set("Authorization", "Bearer dev-token")
			resp, err := suite.NoRedirectClient.Do(req)
			if err != nil {
				t.Fatalf("chunked request to %s: %v", c.Nodes[node].ID, err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(raw), `"error":"payload_too_large"`) {
				t.Fatalf("chunked request to %s: %d %s", c.Nodes[node].ID, resp.StatusCode, raw)
			}
		}
		// A body at the limit passes. Replicating it can cost the leader its
		// lease on a busy machine; the 5xx of that moment is an answer a client
		// repeats.
		wait.Until(t, wait.DefaultTimeout, "a body at the limit to pass through a follower", func() bool {
			r := c.Call(f[0], http.MethodPost, "/v1/codeq/tasks", "dev-token", []byte(suite.Sized(t, limit, task)), nil)
			if r.Status >= http.StatusInternalServerError {
				return false
			}
			c.Expect(r, http.StatusAccepted, "", "a body at the limit through a follower")
			return true
		})
	})

	if got := scrapeForward(c, "/v1/codeq/tasks", "ok"); got < 1 {
		t.Fatalf("codeq_leader_forward_total{route=%q,result=\"ok\"} = %v", "/v1/codeq/tasks", got)
	}
	if got := scrapeForward(c, "/v1/codeq/tasks", "loop"); got < 1 {
		t.Fatalf("codeq_leader_forward_total{route=%q,result=\"loop\"} = %v", "/v1/codeq/tasks", got)
	}
}

func scrapeForward(c *suite.Trio, route, result string) float64 {
	return c.Total("codeq_leader_forward_total", map[string]string{"route": route, "result": result})
}

// TestLeaderForward_CleanupThroughFollower: the admin cleanup writes, so a
// follower forwards it instead of answering that it does not lead. With
// several shards a follower would otherwise answer 200 and remove nothing.
func TestLeaderForward_CleanupThroughFollower(t *testing.T) {
	node.Parallel(t)
	const cleanup = "/v1/codeq/admin/tasks/cleanup"
	for name, shards := range map[string]int{"one shard": 1, "two shards": 2} {
		t.Run(name, func(t *testing.T) {
			c := suite.StartTrio(t, suite.TrioOptions{Shards: shards, HTTPPeers: true, Base: suite.OneToken})
			leader := c.WaitLeaderOfAll(30 * time.Second)
			before := scrapeForward(c, cleanup, "ok")
			for i, f := range c.Others(leader) {
				r := c.Call(f, http.MethodPost, cleanup, "dev-token", map[string]any{}, nil)
				c.Expect(r, http.StatusOK, "", "cleanup via follower")
				if got := scrapeForward(c, cleanup, "ok") - before; got != float64(i+1) {
					t.Fatalf("%v forwarded cleanups after %d calls to followers", got, i+1)
				}
			}
			future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			r := c.Call(c.Others(leader)[0], http.MethodPost, cleanup, "dev-token", map[string]any{"before": future}, nil)
			if r.Status != http.StatusBadRequest {
				t.Fatalf("a future cutoff through a follower answered %d %s", r.Status, r.Raw)
			}
		})
	}
}

// TestLeaderForward_LeaderLossMidRequestIsAmbiguous: the forwarded request
// already reached the leader when it was lost, so the follower cannot know
// whether it was applied. It answers 502 leader_forward_interrupted without
// Retry-After, fast; requests that cannot have reached a leader keep 503.
func TestLeaderForward_LeaderLossMidRequestIsAmbiguous(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(30 * time.Second)
	f := c.Others(leader)

	done := make(chan suite.FwdResp, 1)
	start := time.Now()
	go func() { done <- c.Claim(f[0], "dev-token", 8) }()
	time.Sleep(700 * time.Millisecond) // the forwarded long-poll is now waiting on the leader
	c.Nodes[leader].Close()
	r := <-done
	c.Expect(r, http.StatusBadGateway, "leader_forward_interrupted", "leader lost mid-request")
	if time.Since(start) >= 8*time.Second {
		t.Fatalf("follower waited %s instead of failing fast", time.Since(start))
	}

	// The survivors elect a new leader; a client retry through either
	// survivor then succeeds, still without any 307.
	deadline := time.Now().Add(10 * time.Second)
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		node := f[attempt%len(f)]
		r = c.Call(node, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": attempt}, nil)
		if r.Status == http.StatusAccepted {
			return
		}
		c.Expect(r, http.StatusServiceUnavailable, "leader_unavailable", "retry during election")
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no write accepted after failover (last %d %s)", r.Status, r.Raw)
}

func TestLeaderForward_UnconfiguredPeersAreRefused(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: false, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(30 * time.Second)
	f := c.Others(leader)
	body := map[string]any{"command": "GENERATE_MASTER", "payload": 1}
	c.Expect(c.Call(f[0], http.MethodPost, "/v1/codeq/tasks", "dev-token", body, nil), http.StatusServiceUnavailable, "leader_unavailable", "single write")
	c.Expect(c.Call(f[0], http.MethodPost, fwdBatchPath, "dev-token", map[string]any{"tasks": []any{body, body}}, nil), http.StatusServiceUnavailable, "leader_unavailable", "batch write")
	c.Expect(c.Claim(f[1], "dev-token", 1), http.StatusServiceUnavailable, "leader_unavailable", "claim")
	stats := c.Call(leader, http.MethodGet, "/v1/codeq/admin/queues/GENERATE_MASTER", "dev-token", nil, nil)
	c.Expect(stats, http.StatusOK, "", "queue stats")
	if stats.Body["ready"] != float64(0) {
		t.Fatalf("refused follower writes enqueued tasks: %s", stats.Raw)
	}
}

// TestLeaderForward_MuxMultiShard covers RAFT_MUX_ENABLED with four Raft
// groups. With one leader for every group a follower forwards whole
// batches; after failover each survivor keeps the legacy per-item batch
// semantics for the groups it leads, and a node leading no group either
// forwards (one leader for all) or answers 503, never per-item failure.
func TestLeaderForward_MuxMultiShard(t *testing.T) {
	node.Parallel(t)
	const shards = 4
	c := suite.StartTrio(t, suite.TrioOptions{Shards: shards, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(30 * time.Second)
	items := make([]any, 0, 8)
	for i := range 8 {
		items = append(items, map[string]any{"command": "GENERATE_MASTER", "payload": i})
	}
	for _, f := range c.Others(leader) {
		r := c.Call(f, http.MethodPost, fwdBatchPath, "dev-token", map[string]any{"tasks": items}, nil)
		c.Expect(r, http.StatusOK, "", "multi-group batch via follower")
		for _, it := range suite.BatchItems(t, r, "multi-group batch") {
			if it["error"] != nil {
				t.Fatalf("whole-batch forward produced a per-item failure: %s", r.Raw)
			}
		}
	}

	left, leads := c.StopLeaderOfAll(leader)
	for _, n := range left {
		r := c.Call(n, http.MethodPost, fwdBatchPath, "dev-token", map[string]any{"tasks": items}, nil)
		t.Logf("%s (leads %d): batch -> %d", c.Nodes[n].ID, leads[n], r.Status)
		switch {
		case leads[n] > 0:
			c.Expect(r, http.StatusOK, "", "partial leader keeps per-item semantics")
			for _, it := range suite.BatchItems(t, r, "partial leader") {
				if e, _ := it["error"].(string); it["task"] == nil && e != "leader_unavailable" {
					t.Fatalf("unexpected per-item error: %s", r.Raw)
				}
			}
		case r.Status == http.StatusOK:
			for _, it := range suite.BatchItems(t, r, "forwarded") {
				if it["error"] != nil {
					t.Fatalf("forwarded batch item failed: %s", r.Raw)
				}
			}
		default:
			c.Expect(r, http.StatusServiceUnavailable, "leader_unavailable", "no group led here and no single leader")
		}
	}
}

// TestLeaderForward_BindingTokensReauthorizedOnLeader proves the leader
// re-runs C1 for forwarded binding-scoped tokens: every refusal that only
// the controller can decide is still returned through a follower, and the
// forwarding header grants nothing.
func TestLeaderForward_BindingTokensReauthorizedOnLeader(t *testing.T) {
	node.Parallel(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa: %v", err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := base64.RawURLEncoding.EncodeToString(key.N.Bytes())
		_, _ = fmt.Fprintf(w, `{"keys":[{"kty":"RSA","kid":%q,"n":%q,"e":"AQAB"}]}`, "binding-kid", n)
	}))
	t.Cleanup(jwks.Close)
	s := &suite.Suite{T: t, Key: key}
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Token: suite.StaticProducer, Base: func(t *testing.T) *node.Settings {
		t.Helper()
		s.T = t
		return s.ConfigFor(jwks.URL)
	}})
	leader := c.WaitLeaderOfAll(30 * time.Second)
	f := c.Others(leader)
	publish := s.BindingToken("Publish", "acme", "orders", "pod-1", nil)
	subscribe := s.BindingToken("Subscribe", "acme", "orders", "pod-1", nil)
	otherTenant := s.BindingToken("Subscribe", "other", "orders", "pod-1", nil)

	id := c.Create(f[0], publish, "orders")
	r := c.Call(f[0], http.MethodPost, "/v1/codeq/tasks", publish, map[string]any{"command": fwdOtherTopic, "payload": 1}, nil)
	c.Expect(r, http.StatusForbidden, "event_type_not_allowed", "other command via follower")
	r = c.Call(f[0], http.MethodPost, "/v1/codeq/tasks", publish, map[string]any{"command": "orders", "payload": 1, "webhook": "http://169.254.169.254/"}, nil)
	c.Expect(r, http.StatusForbidden, "webhook_not_allowed", "webhook via follower")
	r = c.Call(f[1], http.MethodPost, fwdBatchPath, publish, map[string]any{"tasks": []any{
		map[string]any{"command": "orders", "payload": 1}, map[string]any{"command": "other", "payload": 1},
	}}, nil)
	c.Expect(r, http.StatusForbidden, "event_type_not_allowed", "batch via follower")
	if r.Body["index"] != float64(1) {
		t.Fatalf("batch index = %v", r.Body["index"])
	}
	c.Expect(c.Call(f[0], http.MethodGet, "/v1/codeq/admin/queues", publish, nil, nil), http.StatusForbidden, "route_not_allowed", "admin via follower")
	c.Expect(c.Call(f[0], http.MethodPost, "/v1/codeq/tasks/claim", publish, map[string]any{}, nil), http.StatusUnauthorized, "", "publish token claims")
	for lacking, token := range map[string]string{
		"a subject":                   s.ScopedToken("acme", strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"), []string{"*"}, func(claims map[string]any) { delete(claims, "sub") }),
		"a scope":                     s.ScopedToken("acme", nil, []string{"*"}),
		"a command in its eventTypes": s.ScopedToken("acme", strings.Fields("codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result"), []string{}),
		"a worker scope":              s.ScopedToken("acme", []string{"codeq:admin"}, nil),
	} {
		for _, row := range suite.WorkerRoutes(t) {
			method, path, _ := strings.Cut(row, " ")
			c.Expect(c.Call(f[0], method, path, token, map[string]any{}, nil), http.StatusForbidden, "forbidden", row+" via follower without "+lacking)
		}
	}

	// The claim names no command: the topic comes from the grant.
	r = c.Call(f[1], http.MethodPost, "/v1/codeq/tasks/claim", subscribe, map[string]any{"leaseSeconds": 60, "waitSeconds": 0}, nil)
	c.Expect(r, http.StatusOK, "", "subscribe claim via follower")
	if r.Body["id"] != id || r.Body["tenantId"] != "acme" {
		t.Fatalf("claimed %s", r.Raw)
	}
	hb := "/v1/codeq/tasks/" + id + "/heartbeat"
	c.Expect(c.Call(f[0], http.MethodPost, hb, otherTenant, map[string]any{}, nil), http.StatusForbidden, "not_lease_owner", "cross-tenant heartbeat via follower")
	c.Expect(c.Call(leader, http.MethodPost, hb, otherTenant, map[string]any{}, map[string]string{"X-CodeQ-Forwarded": "1"}), http.StatusForbidden, "not_lease_owner", "forged forward header on leader")
	c.Expect(c.Call(f[0], http.MethodPost, hb, subscribe, map[string]any{"extendSeconds": 30}, nil), http.StatusOK, "", "owner heartbeat via follower")
	c.Expect(c.Call(f[1], http.MethodPost, "/v1/codeq/tasks/"+id+"/result", subscribe, map[string]any{"status": "COMPLETED", "result": suite.OkResult}, nil), http.StatusOK, "", "owner result via follower")
}
