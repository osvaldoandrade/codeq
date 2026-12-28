//go:build browser

package server

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestConsoleFitsTheScreen opens every view of the web console at several widths, and
// looks for what is cut, broken or wider than its place. Each view is a subtest, so
// -run 'TestConsoleFitsTheScreen/(seed|audit)' takes only some.
//
// With CODEQ_PICTURES, which names a directory, it also writes a picture of each view
// to it, in light and dark, wide and narrow. They are for people.
func TestConsoleFitsTheScreen(t *testing.T) {
	directory := os.Getenv("CODEQ_PICTURES")
	if directory != "" {
		if err := os.MkdirAll(directory, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	data := json.RawMessage(fmt.Sprintf(`{"path":%q}`, t.TempDir()))
	t.Run("seed", func(t *testing.T) {
		s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.PersistenceConfig = data })
		(&shop{bindingSuite: s}).seed()
	})
	s := newConsoleWorld(t, func(cfg *config.Config) {
		cfg.PersistenceConfig = data
		suiteData(t, cfg, func(db *pebblestore.DB, _ *pebblestore.TaskRepository) {
			age(t, db)
			ageTrail(t, db)
		})
	})
	// A queue is found held back by the claim that would have been next.
	worker := s.workerToken(shopTenant, "crm-1")
	for command, status := range map[string]int{"sync-crm": http.StatusOK, "ship-order": http.StatusNoContent} {
		s.expect(s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}, "leaseSeconds": 600}), status, "", "claim "+command)
	}
	token := administrator(s.bindingSuite, "ana.souza")
	page := s.browser.page(t)
	page.open(s.base + "/console/")
	id := func(command, state string) string {
		listed := s.call(http.MethodGet, pathAdminQueues+"/"+command+"/tasks?limit=1&state="+state, token, nil)
		s.expect(listed, http.StatusOK, "", "a task of "+command)
		return listed.body[keyTasks].([]any)[0].(map[string]any)[keyID].(string)
	}
	latest := func(action string) string {
		listed := s.call(http.MethodGet, pathAudit+"?limit=1&action="+action, token, nil)
		s.expect(listed, http.StatusOK, "", "a record of "+action)
		found := listed.body["records"].([]any)[0].(map[string]any)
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
			meddle := func(rw http.ResponseWriter, r *http.Request) bool {
				answer, ok := answers[r.URL.Path]
				if ok {
					rw.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rw, answer)
				}
				return ok
			}
			s.meddle.Store(&meddle)
			page.open(s.base + "/console/" + one.address)
			page.until("the view "+one.address, "document.querySelector('h1') && !document.body.innerText.includes('Loading …')")
			view(one.name)
		})
	}
	t.Run("what opens", func(t *testing.T) {
		page.t = t
		page.open(s.base + "/console/queues?name=charge-card")
		page.click("button", "Purge …")
		view("32-purge")
		page.open(s.base + "/console/queues?name=send_email")
		page.click("button", "Pause …")
		page.click("dialog button", "Pause")
		page.shows("Paused send_email")
		view("33-message")
		page.click("button", "Tenant "+shopTenant)
		view("34-menu")
		page.open(s.base + "/console/dead-letters?queue=import-orders")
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
		worker := s.workerToken(shopTenant, name(200))
		changes := func(method, path string, body any) {
			if r := s.call(method, path, administrator(s.bindingSuite, person), body); r.status >= 300 {
				t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
			}
		}
		for range 2 {
			s.expect(s.call(http.MethodPost, pathTasks, s.producerToken(shopTenant), map[string]any{
				keyCommand: command, keyPayload: name(400), keyMetadata: map[string]string{name(64): name(256)}, keyConcurrencyKey: name(128),
			}), http.StatusAccepted, "", "create")
		}
		held := s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}, "leaseSeconds": 600})
		s.expect(held, http.StatusOK, "", "claim")
		task := held.body[keyID].(string)
		s.expect(s.call(http.MethodPost, pathTasks+"/"+task+"/nack", worker, map[string]any{keyDelay: 0, keyReason: name(400)}), http.StatusOK, "", "nack")
		s.expect(s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}, "leaseSeconds": 600}), http.StatusOK, "", "claim again")
		changes(http.MethodPut, pathAdmin+"/schedules/"+name(200), map[string]any{keyCommand: command, "cron": "@daily", keyPayload: name(400)})
		changes(http.MethodPost, pathAdminQueues+"/"+command+"/pause", map[string]any{keyReason: name(200)})
		// The name of a topic and of a subscription has 63 characters at most.
		topic, subscription := name(60), name(60)
		policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1}
		changes(http.MethodPut, topicPath(topic), policy)
		policy["filter"] = map[string]any{keyMetadata: map[string]string{name(64): name(256)}}
		changes(http.MethodPut, subscriptionPath(topic, subscription), policy)
		s.t = t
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
			page.open(s.base + "/console/" + address)
			page.until("the view "+address, "document.querySelector('h1') && !document.body.innerText.includes('Loading …')")
			page.quiet()
			page.fits()
			if t.Failed() {
				t.Fatalf("this is the view %.30s", address)
			}
		}
		page.open(s.base + "/console/queues?name=" + command)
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
	"40-callbacks":              {pathCallbacks: someCallbacks("failed")},
	"41-callbacks-on-their-way": {pathCallbacks: someCallbacks("pending")},
	"24-cluster":                {"/version": buildOfThree, pathMembers: membersOfThree(false)},
	"25-cluster-node-away":      {"/version": buildOfThree, pathMembers: membersOfThree(true)},
}

const buildOfThree = `{"version":"0.9.0","commit":"3f0677db8a5d6a2f0f0f4a8f3a5e3f1f0b7a9c11","builtAt":"2026-12-20T12:00:00Z","goVersion":"go1.26.12",` +
	`"minClusterVersion":0,"maxClusterVersion":4,"clusterVersion":4,"clusterId":"5b0d6c0e-58f1-4ac5-9d55-1f2a0c7b9e10","nodeId":"codeq-1"}`

// membersOfThree is what the leader of a cluster of three nodes says about four
// shards, with one node that is down or not.
func membersOfThree(away bool) string {
	overview := membership.Overview{Cluster: "5b0d6c0e-58f1-4ac5-9d55-1f2a0c7b9e10"}
	for shard := range 4 {
		group := membership.GroupOverview{Number: shard, Leader: "codeq-0"}
		for node := range 3 {
			id := fmt.Sprintf("codeq-%d", node)
			applied, contact := uint64(918_204+31_337*shard-node*shard), int64(node*(11+7*shard))
			m := membership.MemberOverview{
				ID: id, RaftAddr: id + ".codeq-headless.default.svc:7000", HTTPAddr: "http://" + id + ".codeq-headless.default.svc:8080",
				Suffrage: membership.Voter, Leader: node == 0, LastContactMs: &contact, AppliedIndex: &applied,
			}
			if away && node == 2 {
				contact, m.AppliedIndex = 754_000, nil
				m.Problem = m.HTTPAddr + ` has not answered: Get "` + m.HTTPAddr + `/v1/codeq/admin/cluster/node": dial tcp: lookup codeq-2.codeq-headless.default.svc: no such host`
			}
			group.Members = append(group.Members, m)
		}
		overview.Groups = append(overview.Groups, group)
	}
	encoded, _ := json.Marshal(overview)
	return string(encoded)
}

const shopTenant = "shop"

// administrator is the token of somebody who runs the queues of the shop, and the
// installation as well.
func administrator(s *bindingSuite, name string) string {
	return s.scopedToken(shopTenant, []string{auth.ScopeAdmin, auth.ScopeOperator}, nil, func(claims map[string]any) {
		claims[claimSubject] = name
		claims["email"] = name + "@shop.example"
		claims[claimExpiry] = time.Now().Add(8 * time.Hour).Unix()
	})
}

// shop fills a server with what the queues of a shop could look like on a bad
// night.
type shop struct{ *bindingSuite }

func (s *shop) seed() {
	admin, producer, worker := s.adminToken(shopTenant), s.producerToken(shopTenant), s.workerToken(shopTenant, "mailer-7f9c4b-x2x")
	ana, joao := administrator(s.bindingSuite, "ana.souza"), administrator(s.bindingSuite, "joao.lima")
	create := func(command string, n int, fields map[string]any) {
		for start := 0; start < n; start += 100 {
			batch := make([]map[string]any, 0, 100)
			for i := start; i < min(n, start+100); i++ {
				task := map[string]any{
					keyCommand:  command,
					keyPayload:  map[string]any{"orderId": 9007199254740993 + i, "to": fmt.Sprintf("customer-%d@example.com", i), "items": []int{1, 2, 3}},
					keyMetadata: map[string]string{"customer": fmt.Sprintf("c-%d", 1000+i%7), "region": []string{"eu", "us"}[i%2]},
				}
				for name, value := range fields {
					task[name] = value
				}
				batch = append(batch, task)
			}
			r := s.call(http.MethodPost, pathTasks+"/batch", producer, map[string]any{keyTasks: batch})
			if r.status >= 300 || strings.Contains(r.raw, `"error"`) {
				s.t.Fatalf("create %s: %d %s", command, r.status, r.raw)
			}
		}
	}
	claim := func(command string) string {
		r := s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}, "leaseSeconds": 600})
		s.expect(r, http.StatusOK, "", "claim "+command)
		return r.body[keyID].(string)
	}
	act := func(id, action string, body map[string]any) {
		r := s.call(http.MethodPost, pathTasks+"/"+id+"/"+action, worker, body)
		s.expect(r, http.StatusOK, "", action)
	}
	changes := func(who, method, path string, body any) {
		if r := s.call(method, pathAdmin+path, who, body); r.status >= 300 {
			s.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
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
	subscribe("billing", map[string]any{"filter": map[string]any{keyMetadata: map[string]string{"region": "eu", "kind": "order.paid"}}, "deadLetterTopicRef": "failed-charges", "retentionSeconds": 604800})
	subscribe("search-index", map[string]any{"maxConsumers": 1})
	subscribe("audit-log", map[string]any{"maxAttempts": 1})
	for i := range 46 {
		message := map[string]any{
			keyMessageID: fmt.Sprintf("order-%d", i), keyPayload: map[string]any{"orderId": 4700 + i, "total": 12.5},
			keyMetadata: map[string]string{"region": []string{"eu", "us"}[i%2^1], "kind": "order.paid"},
		}
		s.expect(s.call(http.MethodPost, "/v1/codeq/topics/order-events/publish", producer, message), http.StatusAccepted, "", "publish")
	}
	claim("order-events:search-index")
	act(claim("order-events:audit-log"), "nack", map[string]any{keyDelay: 0, keyReason: "disk quota exceeded"})

	create("send_email", 41, nil)
	for i := range 34 {
		id := claim("send_email")
		if i%9 == 0 {
			act(id, "nack", map[string]any{keyDelay: 0, keyReason: "smtp: 421 4.7.0 Try again later, closing connection"})
			continue
		}
		act(id, "result", map[string]any{keyStatus: statusCompleted, keyResult: map[string]any{"messageId": fmt.Sprintf("<%d@mail.shop.example>", i), "accepted": true}})
	}
	create("send_email", 184, map[string]any{"priority": 5})
	for i := range 3 {
		id := claim("send_email")
		act(id, "progress", map[string]any{keyProgress: map[string]any{"step": "render", "percent": 20 + 30*i}})
	}
	create("send_email", 12, map[string]any{keyDelay: 3600})
	create("resize-image", 39, nil)
	claim("resize-image")
	claim("resize-image")
	create("charge-card", 14, map[string]any{keyConcurrencyKey: "customer-1204"})
	create("sync-crm", 10, nil)
	act(claim("sync-crm"), "result", map[string]any{keyStatus: statusCompleted, keyResult: okResult})
	create("export-report", 5, map[string]any{keyDelay: 7200})
	create("render-video", 8, nil)
	create("ship-order", 4, map[string]any{keyConcurrencyKey: "warehouse-3"})
	claim("ship-order")
	create("import-orders", 23, map[string]any{keyMaxAttempts: 2})
	reasons := []string{
		"dial tcp 10.2.0.14:5432: connect: connection refused",
		"row 1841: column \"price\" is not a number: \"12,50\"",
		"context deadline exceeded while reading s3://shop-imports/2026/12/24/orders-0417.csv, giving up after 3 parts of 11 were read",
	}
	for i := range 2 * 23 {
		act(claim("import-orders"), "nack", map[string]any{keyDelay: 0, keyReason: reasons[i%23%3]})
	}
	schedule := func(name string, fields map[string]any) {
		body := map[string]any{keyCommand: name, keyPayload: map[string]any{"dryRun": false, "olderThanDays": 30}}
		for name, value := range fields {
			body[name] = value
		}
		admins(http.MethodPut, "/schedules/"+name, body)
	}
	schedule("nightly-cleanup", map[string]any{"cron": "0 3 * * *", "timezone": "America/Sao_Paulo", "overlap": "skip", "jitterSeconds": 120})
	schedule("crm-sync", map[string]any{"cron": "@every 10m", keyCommand: "sync-crm"})
	schedule("monthly-invoices", map[string]any{"cron": "0 6 1 * *", "paused": true})
	changes(ana, http.MethodPost, "/schedules/nightly-cleanup/run", nil)
	changes(ana, http.MethodPost, "/schedules/nightly-cleanup/run", nil)
	changes(joao, http.MethodPut, "/topics/sync-crm", map[string]any{"priorityTiers": []int{0, 5, 9}, "maxAttempts": 5, "maxDispatchPerSecond": 0.01, "maxConsumers": 20})
	create("resend-invoices", 12, nil)
	held := claim("resend-invoices")
	s.expect(s.call(http.MethodDelete, pathAdmin+"/tasks/"+held, joao, nil), http.StatusConflict, "task_in_progress", "delete a task that a worker holds")
	act(held, "result", map[string]any{keyStatus: statusCompleted, keyResult: okResult})
	changes(joao, http.MethodPost, "/queues/resend-invoices/purge?state=ready&limit=5", nil)
	changes(joao, http.MethodPost, "/queues/resend-invoices/purge?state=ready", nil)
	changes(ana, http.MethodPost, "/queues/charge-card/pause", map[string]any{keyReason: "Payment provider is down, INC-4211"})
}

// age moves the times of the stored tasks into the past, each by another time,
// so that the pictures do not show everything as of this second. The entries of
// the finished tasks move along.
func age(t *testing.T, db *pebblestore.DB) {
	t.Helper()
	prefix := pebblestore.KeyTask("")
	it, err := db.Iter(prefix, append(prefix[:len(prefix):len(prefix)], 0xff))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()
	for ok := it.First(); ok; ok = it.Next() {
		var task map[string]any
		if err := json.Unmarshal(it.Value(), &task); err != nil {
			t.Fatal(err)
		}
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(task[keyID].(string)))
		by := time.Duration(hash.Sum32()%90) * time.Second
		switch {
		case task[keyStatus] == statusCompleted:
			by *= 40
		case task[keyStatus] == statusFailed:
			by *= 900
		case task[keyCommand] == "render-video", task[keyCommand] == "charge-card":
			by = by*3 + 40*time.Minute
		}
		before := done(t, task)
		shift(task, by)
		after := done(t, task)
		raw, err := json.Marshal(task)
		if err == nil {
			err = db.Set(append([]byte(nil), it.Key()...), raw)
		}
		if err == nil && before != nil {
			err = db.Delete(before)
		}
		if err == nil && after != nil {
			err = db.Set(after, []byte(task[keyStatus].(string)))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// ageTrail does the same with the audit trail: the older a record is, the longer ago
// was the one before it. The time is in the key of a record too, behind the tenant.
func ageTrail(t *testing.T, db *pebblestore.DB) {
	t.Helper()
	prefix := "codeq/admin/audit/" + shopTenant + "/"
	it, err := db.Iter([]byte(prefix), append([]byte(prefix), 0xff))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()
	by := 40 * time.Minute
	for ok := it.Last(); ok; ok = it.Prev() {
		var record map[string]any
		if err := json.Unmarshal(it.Value(), &record); err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse(time.RFC3339Nano, record["at"].(string))
		if err != nil {
			t.Fatal(err)
		}
		at, by = at.Add(-by), by*8/5
		record["at"] = at.Format(time.RFC3339Nano)
		raw, err := json.Marshal(record)
		if err == nil {
			err = db.Delete(append([]byte(nil), it.Key()...))
		}
		if err == nil {
			key := binary.BigEndian.AppendUint64([]byte(prefix), uint64(at.UnixNano()))
			err = db.Set(append(append(key, '/'), record[keyID].(string)...), raw)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// done is the key under which a finished task is listed.
func done(t *testing.T, task map[string]any) []byte {
	t.Helper()
	finished, ok := task["finishedAt"].(string)
	if !ok {
		return nil
	}
	at, err := time.Parse(time.RFC3339Nano, finished)
	if err != nil {
		t.Fatal(err)
	}
	return pebblestore.KeyDone(domain.Command(task[keyCommand].(string)), task[keyTenantID].(string), uint64(at.Unix()), task[keyID].(string))
}

func shift(value any, by time.Duration) {
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			shift(item, by)
		}
	case map[string]any:
		for name, item := range value {
			text, _ := item.(string)
			at, err := time.Parse(time.RFC3339Nano, text)
			if err != nil {
				shift(item, by)
				continue
			}
			if strings.HasSuffix(name, "At") {
				value[name] = at.Add(-by).Format(time.RFC3339Nano)
			}
		}
	}
}
