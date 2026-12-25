//go:build browser

package server

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/browser"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestConsolePictures takes a picture of every view of the web console, in
// light and dark, wide and narrow, and writes them to the directory that
// CODEQ_PICTURES names. It checks nothing: the pictures are for people.
func TestConsolePictures(t *testing.T) {
	directory := os.Getenv("CODEQ_PICTURES")
	if directory == "" {
		t.Skip("CODEQ_PICTURES names no directory")
	}
	if err := os.MkdirAll(directory, 0o750); err != nil {
		t.Fatal(err)
	}
	data := json.RawMessage(fmt.Sprintf(`{"path":%q}`, t.TempDir()))
	t.Run("seed", func(t *testing.T) {
		s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.PersistenceConfig = data })
		(&shop{bindingSuite: s}).seed()
	})
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.PersistenceConfig = data
		cfg.Console.Enabled = true
		suiteData(t, cfg, func(db *pebblestore.DB, _ *pebblestore.TaskRepository) { age(t, db) })
	})
	// A queue is found held back by the claim that would have been next.
	worker := s.workerToken(shopTenant, "crm-1")
	for command, status := range map[string]int{"sync-crm": http.StatusOK, "ship-order": http.StatusNoContent} {
		s.expect(s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}, "leaseSeconds": 600}), status, "", "claim "+command)
	}
	b := browser.Start(t)
	token := s.scopedToken(shopTenant, []string{auth.ScopeAdmin}, nil, func(claims map[string]any) {
		claims[claimSubject] = "ana.souza"
		claims["email"] = "ana.souza@shop.example"
		claims[claimExpiry] = time.Now().Add(8 * time.Hour).Unix()
	})
	page := b.Page(t)
	page.Open(s.base + "/console/")
	id := func(command, state string) string {
		listed := s.call(http.MethodGet, pathAdminQueues+"/"+command+"/tasks?limit=1&state="+state, token, nil)
		s.expect(listed, http.StatusOK, "", "a task of "+command)
		return listed.body[keyTasks].([]any)[0].(map[string]any)[keyID].(string)
	}
	picture := func(name string) {
		page.Quiet()
		for _, look := range []struct {
			name          string
			width, height int
			scheme        string
		}{
			{"wide-light", 1280, 800, "light"}, {"wide-dark", 1280, 800, "dark"},
			{"narrow-light", 390, 844, "light"}, {"narrow-dark", 390, 844, "dark"},
		} {
			page.Look(look.width, look.height, look.scheme)
			page.Eval("new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done)))", nil)
			page.Picture(filepath.Join(directory, name+"-"+look.name+".png"))
		}
		page.Look(1280, 800, "light")
	}
	page.Look(1280, 800, "light")
	picture("01-sign-in")
	page.Click("input[type=password]", "")
	page.Type(token)
	page.Click("button", "Sign in")
	page.Shows("Tenant " + shopTenant)
	for _, view := range []struct{ name, address string }{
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
		{"15-schedules", "schedules"},
		{"16-schedule", "schedules?name=nightly-cleanup"},
		{"17-schedule-edit", "schedules?name=nightly-cleanup&edit=1"},
		{"18-topics", "topics"},
		{"19-topic", "topics?name=charge-card"},
		{"20-topic-edit", "topics?name=charge-card&edit=1"},
		{"21-empty", "tasks?queue=no-such-queue&state=ready"},
		{"22-not-found", "tasks?id=no-such-task"},
	} {
		page.Open(s.base + "/console/" + view.address)
		page.Until("the view "+view.address, "document.querySelector('h1') && !document.body.innerText.includes('Loading …')")
		picture(view.name)
	}
	page.Open(s.base + "/console/queues?name=charge-card")
	page.Click("button", "Purge …")
	picture("23-purge")
	page.Open(s.base + "/console/queues?name=send_email")
	page.Click("button", "Pause …")
	page.Click("dialog button", "Pause")
	page.Shows("Paused send_email")
	picture("24-message")
	page.Click("button", "Tenant "+shopTenant)
	picture("25-menu")
	if complaints := page.Complaints(); len(complaints) > 0 {
		t.Errorf("the browser complained: %q", complaints)
	}
}

const shopTenant = "shop"

// shop fills a server with what the queues of a shop could look like on a bad
// night.
type shop struct{ *bindingSuite }

func (s *shop) seed() {
	admin, producer, worker := s.adminToken(shopTenant), s.producerToken(shopTenant), s.workerToken(shopTenant, "mailer-7f9c4b-x2x")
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
	admins := func(method, path string, body any) {
		if r := s.call(method, pathAdmin+path, admin, body); r.status >= 300 {
			s.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
		}
	}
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
	admins(http.MethodPost, "/queues/charge-card/pause", map[string]any{keyReason: "Payment provider is down, INC-4211"})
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
	admins(http.MethodPost, "/schedules/nightly-cleanup/run", nil)
	admins(http.MethodPost, "/schedules/nightly-cleanup/run", nil)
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
