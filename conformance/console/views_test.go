//go:build browser

package console

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// TestConsoleFitsTheScreen opens every view of the web console at several widths, and
// looks for what is cut, broken or wider than its place. Each view is a subtest, so
// -run 'TestConsoleFitsTheScreen/(seed|audit)' takes only some.
//
// With CODEQ_PICTURES, which names a directory, it also writes a picture of each view
// to it, in light and dark, wide and narrow. They are for people. They have a directory of
// their own there, next to those of the test in the process of the server.
func TestConsoleFitsTheScreen(t *testing.T) {
	t.Parallel()
	directory := os.Getenv("CODEQ_PICTURES")
	if directory != "" {
		directory = filepath.Join(directory, "conformance")
		if err := os.MkdirAll(directory, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	s := newConsoleWorld(t)
	t.Run("seed", func(t *testing.T) {
		s.T = t
		(&shop{Suite: s.Suite}).seed()
	})
	s.T = t
	s.Reboot() // the limits of the queues begin anew
	// A queue is found held back by the claim that would have been next.
	worker := s.WorkerToken(shopTenant, "crm-1")
	for command, status := range map[string]int{"sync-crm": http.StatusOK, "ship-order": http.StatusNoContent} {
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}, "leaseSeconds": 600}), status, "", "claim "+command)
	}
	token := administrator(s.Suite, "ana.souza")
	page := s.browser.page(t)
	page.open(s.Base + "/console/")
	id := func(command, state string) string {
		listed := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command+"/tasks?limit=1&state="+state, token, nil)
		s.Expect(listed, http.StatusOK, "", "a task of "+command)
		return listed.Body["tasks"].([]any)[0].(map[string]any)["id"].(string)
	}
	latest := func(action string) string {
		listed := s.Call(http.MethodGet, "/v1/codeq/admin/audit?limit=1&action="+action, token, nil)
		s.Expect(listed, http.StatusOK, "", "a record of "+action)
		found := listed.Body["records"].([]any)[0].(map[string]any)
		return url.Values{"id": {found["id"].(string)}, "at": {found["at"].(string)}}.Encode()
	}
	view := func(name string) {
		page.quiet()
		page.fits()
		if directory != "" {
			page.pictures(filepath.Join(directory, name))
		}
	}
	page.look(1280, 800, "light")
	view("01-sign-in")
	page.click("input[type=password]", "")
	page.write(token)
	page.click("button", "Sign in")
	page.shows("Tenant " + shopTenant)
	for _, one := range []struct{ name, address string }{
		{"02-queues", "queues"},
		{"03-queue", "queues?name=send_email"},
		{"04-queue-paused", "queues?name=charge-card"},
		{"05-queue-limit", "queues?name=resize-image"},
		{"06-tasks", "tasks"},
		{"07-tasks-ready", "tasks?queue=send_email&state=ready"},
		{"08-tasks-in-progress", "tasks?queue=send_email&state=inProgress"},
		{"09-tasks-completed", "tasks?queue=send_email&state=completed"},
		{"10-task-in-progress", "tasks?id=" + id("send_email", "inProgress")},
		{"11-task-failed", "tasks?id=" + id("import-orders", "failed")},
		{"12-task-completed", "tasks?id=" + id("send_email", "completed")},
		{"13-dead-letters", "dead-letters"},
		{"14-dead-letters-queue", "dead-letters?queue=import-orders"},
		{"40-callbacks", "callbacks"},
		{"41-callbacks-on-their-way", "callbacks?state=pending"},
		{"42-callbacks-none", "callbacks"},
		{"15-schedules", "schedules"},
		{"16-schedule", "schedules?name=nightly-cleanup"},
		{"17-schedule-edit", "schedules?name=nightly-cleanup&edit=1"},
		{"18-topics", "topics"},
		{"19-topic", "topics?name=charge-card"},
		{"20-topic-edit", "topics?name=charge-card&edit=1"},
		{"36-topic-subscriptions", "topics?name=order-events"},
		{"37-subscription", "topics?name=order-events&subscription=billing"},
		{"38-subscription-edit", "topics?name=order-events&subscription=billing&edit=1"},
		{"39-task-of-a-message", "tasks?id=order-7%3Abilling"},
		{"21-audit", "audit"},
		{"22-audit-record", "audit?" + latest("queue.pause")},
		{"23-audit-filter", "audit?action=queue.purge&target=import-orders"},
		{"24-cluster", "cluster"},
		{"25-cluster-node-away", "cluster"},
		{"26-cluster-none", "cluster"},
		{"30-empty", "tasks?queue=no-such-queue&state=ready"},
		{"31-not-found", "tasks?id=no-such-task"},
	} {
		t.Run(one.name, func(t *testing.T) {
			page.t = t
			answers := standIns[one.name]
			s.meddle(func(rw http.ResponseWriter, r *http.Request) bool {
				answer, ok := answers[r.URL.Path]
				if ok {
					rw.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rw, answer)
				}
				return ok
			})
			page.open(s.Base + "/console/" + one.address)
			page.until("the view "+one.address, "document.querySelector('h1') && !document.body.innerText.includes('Loading …')")
			view(one.name)
		})
	}
	t.Run("what opens", func(t *testing.T) {
		page.t = t
		page.open(s.Base + "/console/queues?name=charge-card")
		page.click("button", "Purge …")
		view("32-purge")
		page.open(s.Base + "/console/queues?name=send_email")
		page.click("button", "Pause …")
		page.click("dialog button", "Pause")
		page.shows("Paused send_email")
		view("33-message")
		page.click("button", "Tenant "+shopTenant)
		view("34-menu")
		page.open(s.Base + "/console/dead-letters?queue=import-orders")
		page.shows("Updated")
		page.press("Tab")
		page.eval("document.querySelector('tbody a').focus()", nil)
		view("35-row-with-the-focus")
	})
	t.Run("long names", func(t *testing.T) {
		page.t = t
		// Nowhere in it a browser would break a line by itself.
		name := func(length int) string { return strings.Repeat("wide", length/4) }
		command, person := name(200), name(200)
		worker := s.WorkerToken(shopTenant, name(200))
		changes := func(method, path string, body any) {
			if r := s.Call(method, path, administrator(s.Suite, person), body); r.Status >= 300 {
				t.Fatalf("%s %s: %d %s", method, path, r.Status, r.Raw)
			}
		}
		for range 2 {
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks", s.ProducerToken(shopTenant), map[string]any{
				"command": command, "payload": name(400), "metadata": map[string]string{name(64): name(256)}, "concurrencyKey": name(128),
			}), http.StatusAccepted, "", "create")
		}
		held := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}, "leaseSeconds": 600})
		s.Expect(held, http.StatusOK, "", "claim")
		task := held.Body["id"].(string)
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+task+"/nack", worker, map[string]any{"delaySeconds": 0, "reason": name(400)}), http.StatusOK, "", "nack")
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}, "leaseSeconds": 600}), http.StatusOK, "", "claim again")
		changes(http.MethodPut, "/v1/codeq/admin/schedules/"+name(200), map[string]any{"command": command, "cron": "@daily", "payload": name(400)})
		changes(http.MethodPost, "/v1/codeq/admin/queues/"+command+"/pause", map[string]any{"reason": name(200)})
		// The name of a topic and of a subscription has 63 characters at most.
		topic, subscription := name(60), name(60)
		policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1}
		changes(http.MethodPut, "/v1/codeq/admin/topics/"+topic, policy)
		policy["filter"] = map[string]any{"metadata": map[string]string{name(64): name(256)}}
		changes(http.MethodPut, "/v1/codeq/admin/topics/"+topic+"/subscriptions/"+subscription, policy)
		s.T = t
		s.instead(http.MethodGet, "/admin/callbacks", func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(rw, `{"callbacks": [{"id": "evt-%[1]s", "type": "task.completed", "state": %[2]q, "taskId": %[1]q, "command": %[1]q,
				"webhook": "https://%[1]s", "lastError": %[1]q, "attempts": 1900, "lastAttemptAt": "2026-12-25T10:00:21Z", "nextAttemptAt": "2099-12-25T10:00:21Z"}]}`,
				name(200), r.URL.Query().Get("state"))
		})
		for _, address := range []string{
			"queues", "queues?name=" + command, "tasks?queue=" + command + "&state=ready", "tasks?queue=" + command + "&state=inProgress",
			"tasks?id=" + task, "schedules", "schedules?name=" + name(200), "schedules?name=" + name(200) + "&edit=1", "audit",
			"audit?" + latest("queue.pause"), "topics", "topics?name=" + topic, "topics?name=" + topic + "&subscription=" + subscription,
			"topics?name=" + topic + "&subscription=" + subscription + "&edit=1", "callbacks", "callbacks?state=pending",
		} {
			page.open(s.Base + "/console/" + address)
			page.until("the view "+address, "document.querySelector('h1') && !document.body.innerText.includes('Loading …')")
			page.quiet()
			page.fits()
			if t.Failed() {
				t.Fatalf("this is the view %.30s", address)
			}
		}
		page.open(s.Base + "/console/queues?name=" + command)
		page.click("button", "Purge …")
		page.fits()
	})
	if complaints := page.complaints(); len(complaints) > 0 {
		t.Errorf("the browser complained: %q", complaints)
	}
}

// fits fails the test for what is cut, broken or wider than its place, at widths from
// a large window down to 320 pixels. That is what the page has left of an ordinary
// window when somebody enlarges it to 400 percent. In between a table may scroll.
func (p *chromePage) fits() {
	p.t.Helper()
	for _, width := range []int{1280, 1024, 800, 390, 320} {
		p.look(width, 800, "light")
		p.settle()
		var found []string
		p.eval(fmt.Sprintf("(%s)(%t)", misfits, width == 1024 || width == 800), &found)
		if len(found) > 0 {
			p.t.Errorf("at %d pixels: %s", width, strings.Join(found, "; "))
		}
	}
	p.look(1280, 800, "light")
	p.settle()
}

// settle waits until the browser has laid out the page for a new look.
func (p *chromePage) settle() {
	p.t.Helper()
	p.eval("new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done)))", nil)
}

// misfits lists what does not fit. A text that is cut on purpose has an ellipsis, and
// a text of some lines has a place that scrolls. The place of a table is four pixels
// wider on each side than what is around it, for the outline of what has the focus.
const misfits = `(tablesScroll) => {
	const found = [];
	const say = (element, what) => found.push(element.localName + '.' + element.className + ' "' + element.textContent.slice(0, 60) + '" ' + what);
	const visible = [...document.querySelectorAll('body *')].filter((element) => element.checkVisibility() && !element.closest('svg, pre, .unseen, .skip, select, textarea'));
	const wide = visible.filter((element) => element.localName !== 'input' && element.clientWidth > 0 && !(tablesScroll && element.matches('.table')) &&
		element.scrollWidth > element.clientWidth + (element.querySelector('.table') ? 5 : 1) && getComputedStyle(element).textOverflow !== 'ellipsis');
	for (const element of wide) {
		if (!wide.some((other) => other !== element && element.contains(other))) say(element, 'takes ' + element.scrollWidth + ' pixels and has ' + element.clientWidth);
	}
	for (const element of visible.filter((one) => one.matches('td.number:not(:has(time)), .relative, .figures .value, button, .exact > span'))) {
		const range = document.createRange();
		range.selectNodeContents(element);
		const lines = [...range.getClientRects()].filter(({ width }) => width > 0);
		if (lines.some(({ top }) => top >= lines[0].bottom)) say(element, 'is broken');
	}
	if (document.documentElement.scrollWidth > innerWidth) found.push('the page takes ' + document.documentElement.scrollWidth + ' pixels');
	return found.slice(0, 5);
}`

// pictures takes a picture of the page in each of its looks. name is the path of the
// files without their end.
func (p *chromePage) pictures(name string) {
	p.t.Helper()
	for _, look := range []struct {
		name          string
		width, height int
		scheme        string
	}{
		{"wide-light", 1280, 800, "light"},
		{"wide-dark", 1280, 800, "dark"},
		{"narrow-light", 390, 844, "light"},
		{"narrow-dark", 390, 844, "dark"},
	} {
		p.look(look.width, look.height, look.scheme)
		p.settle()
		p.picture(name + "-" + look.name + ".png")
	}
	p.look(1280, 800, "light")
}

// standIns has answers that the server of this test does not give by itself, for the
// view of that name: it runs alone, and no receiver of a callback is down for a day.
var standIns = map[string]map[string]string{
	"40-callbacks":              {"/v1/codeq/admin/callbacks": someCallbacks("failed")},
	"41-callbacks-on-their-way": {"/v1/codeq/admin/callbacks": someCallbacks("pending")},
	"24-cluster":                {"/version": buildOfThree, "/v1/codeq/admin/cluster/members": membersOfThree(false)},
	"25-cluster-node-away":      {"/version": buildOfThree, "/v1/codeq/admin/cluster/members": membersOfThree(true)},
}

const buildOfThree = `{"version":"0.9.0","commit":"3f0677db8a5d6a2f0f0f4a8f3a5e3f1f0b7a9c11","builtAt":"2026-12-20T12:00:00Z","goVersion":"go1.26.12",` +
	`"dataFormatVersion":3,"formed":true,"clusterId":"5b0d6c0e-58f1-4ac5-9d55-1f2a0c7b9e10","nodeId":"codeq-1"}`

// membersOfThree is what the leader of a cluster of three nodes says about four
// shards, with one node that is down or not.
func membersOfThree(away bool) string {
	overview := adminclient.Cluster{ID: "5b0d6c0e-58f1-4ac5-9d55-1f2a0c7b9e10"}
	for shard := range 4 {
		group := adminclient.Shard{Number: shard, Leader: "codeq-0"}
		for node := range 3 {
			id := fmt.Sprintf("codeq-%d", node)
			applied, contact := uint64(918_204+31_337*shard-node*shard), int64(node*(11+7*shard))
			m := adminclient.ShardMember{
				ID: id, RaftAddr: id + ".codeq-headless.default.svc:7000", HTTPAddr: "http://" + id + ".codeq-headless.default.svc:8080",
				Suffrage: "voter", Leader: node == 0, LastContactMs: &contact, AppliedIndex: &applied,
			}
			if away && node == 2 {
				contact, m.AppliedIndex = 754_000, nil
				m.Problem = m.HTTPAddr + ` has not answered: Get "` + m.HTTPAddr + `/v1/codeq/admin/cluster/node": dial tcp: lookup codeq-2.codeq-headless.default.svc: no such host`
			}
			group.Members = append(group.Members, m)
		}
		overview.Shards = append(overview.Shards, group)
	}
	encoded, _ := json.Marshal(overview)
	return string(encoded)
}

const shopTenant = "shop"

// administrator is the token of somebody who runs the queues of the shop, and the
// installation as well.
func administrator(s *suite.Suite, name string) string {
	return s.ScopedToken(shopTenant, []string{"codeq:admin", "codeq:operator"}, nil, func(claims map[string]any) {
		claims["sub"] = name
		claims["email"] = name + "@shop.example"
		claims["exp"] = time.Now().Add(8 * time.Hour).Unix()
	})
}

// shop fills a server with what the queues of a shop could look like on a bad
// night.
type shop struct{ *suite.Suite }

func (s *shop) seed() {
	admin, producer, worker := s.AdminToken(shopTenant), s.ProducerToken(shopTenant), s.WorkerToken(shopTenant, "mailer-7f9c4b-x2x")
	ana, joao := administrator(s.Suite, "ana.souza"), administrator(s.Suite, "joao.lima")
	create := func(command string, n int, fields map[string]any) {
		for start := 0; start < n; start += 100 {
			batch := make([]map[string]any, 0, 100)
			for i := start; i < min(n, start+100); i++ {
				task := map[string]any{
					"command":  command,
					"payload":  map[string]any{"orderId": 9007199254740993 + i, "to": fmt.Sprintf("customer-%d@example.com", i), "items": []int{1, 2, 3}},
					"metadata": map[string]string{"customer": fmt.Sprintf("c-%d", 1000+i%7), "region": []string{"eu", "us"}[i%2]},
				}
				for name, value := range fields {
					task[name] = value
				}
				batch = append(batch, task)
			}
			r := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", producer, map[string]any{"tasks": batch})
			if r.Status >= 300 || strings.Contains(r.Raw, `"error"`) {
				s.T.Fatalf("create %s: %d %s", command, r.Status, r.Raw)
			}
		}
	}
	claim := func(command string) string {
		r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}, "leaseSeconds": 600})
		s.Expect(r, http.StatusOK, "", "claim "+command)
		return r.Body["id"].(string)
	}
	act := func(id, action string, body map[string]any) {
		r := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/"+action, worker, body)
		s.Expect(r, http.StatusOK, "", action)
	}
	changes := func(who, method, path string, body any) {
		if r := s.Call(method, "/v1/codeq/admin"+path, who, body); r.Status >= 300 {
			s.T.Fatalf("%s %s: %d %s", method, path, r.Status, r.Raw)
		}
	}
	admins := func(method, path string, body any) { changes(admin, method, path, body) }
	policy := func(topic string, fields map[string]any) {
		body := map[string]any{"priorityTiers": []int{0, 5, 9}, "maxAttempts": 5}
		for name, value := range fields {
			body[name] = value
		}
		admins(http.MethodPut, "/topics/"+topic, body)
	}

	policy("resize-image", map[string]any{"maxConsumers": 2, "retry": map[string]any{"policy": "exp_full_jitter", "baseSeconds": 5, "maxSeconds": 900}})
	policy("charge-card", map[string]any{"priorityTiers": []int{0}, "ordered": true, "maxConsumers": 50, "deadLetterTopicRef": "failed-charges", "retentionSeconds": 604800, "dlqRetentionSeconds": 2592000})
	policy("sync-crm", map[string]any{"maxDispatchPerSecond": 0.01, "maxConsumers": 20})

	policy("order-events", nil)
	subscribe := func(name string, fields map[string]any) {
		body := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 10}
		for name, value := range fields {
			body[name] = value
		}
		admins(http.MethodPut, "/topics/order-events/subscriptions/"+name, body)
	}
	subscribe("billing", map[string]any{"filter": map[string]any{"metadata": map[string]string{"region": "eu", "kind": "order.paid"}}, "deadLetterTopicRef": "failed-charges", "retentionSeconds": 604800})
	subscribe("search-index", map[string]any{"maxConsumers": 1})
	subscribe("audit-log", map[string]any{"maxAttempts": 1})
	for i := range 46 {
		message := map[string]any{
			"messageId": fmt.Sprintf("order-%d", i), "payload": map[string]any{"orderId": 4700 + i, "total": 12.5},
			"metadata": map[string]string{"region": []string{"eu", "us"}[i%2^1], "kind": "order.paid"},
		}
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/topics/order-events/publish", producer, message), http.StatusAccepted, "", "publish")
	}
	claim("order-events:search-index")
	act(claim("order-events:audit-log"), "nack", map[string]any{"delaySeconds": 0, "reason": "disk quota exceeded"})

	create("send_email", 41, nil)
	for i := range 34 {
		id := claim("send_email")
		if i%9 == 0 {
			act(id, "nack", map[string]any{"delaySeconds": 0, "reason": "smtp: 421 4.7.0 Try again later, closing connection"})
			continue
		}
		act(id, "result", map[string]any{"status": "COMPLETED", "result": map[string]any{"messageId": fmt.Sprintf("<%d@mail.shop.example>", i), "accepted": true}})
	}
	create("send_email", 184, map[string]any{"priority": 5})
	for i := range 3 {
		id := claim("send_email")
		act(id, "progress", map[string]any{"progress": map[string]any{"step": "render", "percent": 20 + 30*i}})
	}
	create("send_email", 12, map[string]any{"delaySeconds": 3600})
	create("resize-image", 39, nil)
	claim("resize-image")
	claim("resize-image")
	create("charge-card", 14, map[string]any{"concurrencyKey": "customer-1204"})
	create("sync-crm", 10, nil)
	act(claim("sync-crm"), "result", map[string]any{"status": "COMPLETED", "result": suite.OkResult})
	create("export-report", 5, map[string]any{"delaySeconds": 7200})
	create("render-video", 8, nil)
	create("ship-order", 4, map[string]any{"concurrencyKey": "warehouse-3"})
	claim("ship-order")
	create("import-orders", 23, map[string]any{"maxAttempts": 2})
	reasons := []string{
		"dial tcp 10.2.0.14:5432: connect: connection refused",
		"row 1841: column \"price\" is not a number: \"12,50\"",
		"context deadline exceeded while reading s3://shop-imports/2026/12/24/orders-0417.csv, giving up after 3 parts of 11 were read",
	}
	for i := range 2 * 23 {
		act(claim("import-orders"), "nack", map[string]any{"delaySeconds": 0, "reason": reasons[i%23%3]})
	}
	schedule := func(name string, fields map[string]any) {
		body := map[string]any{"command": name, "payload": map[string]any{"dryRun": false, "olderThanDays": 30}}
		for name, value := range fields {
			body[name] = value
		}
		admins(http.MethodPut, "/schedules/"+name, body)
	}
	schedule("nightly-cleanup", map[string]any{"cron": "0 3 * * *", "timezone": "America/Sao_Paulo", "overlap": "skip", "jitterSeconds": 120})
	schedule("crm-sync", map[string]any{"cron": "@every 10m", "command": "sync-crm"})
	schedule("monthly-invoices", map[string]any{"cron": "0 6 1 * *", "paused": true})
	changes(ana, http.MethodPost, "/schedules/nightly-cleanup/run", nil)
	changes(ana, http.MethodPost, "/schedules/nightly-cleanup/run", nil)
	changes(joao, http.MethodPut, "/topics/sync-crm", map[string]any{"priorityTiers": []int{0, 5, 9}, "maxAttempts": 5, "maxDispatchPerSecond": 0.01, "maxConsumers": 20})
	create("resend-invoices", 12, nil)
	held := claim("resend-invoices")
	s.Expect(s.Call(http.MethodDelete, "/v1/codeq/admin/tasks/"+held, joao, nil), http.StatusConflict, "task_in_progress", "delete a task that a worker holds")
	act(held, "result", map[string]any{"status": "COMPLETED", "result": suite.OkResult})
	changes(joao, http.MethodPost, "/queues/resend-invoices/purge?state=ready&limit=5", nil)
	changes(joao, http.MethodPost, "/queues/resend-invoices/purge?state=ready", nil)
	changes(ana, http.MethodPost, "/queues/charge-card/pause", map[string]any{"reason": "Payment provider is down, INC-4211"})
}
