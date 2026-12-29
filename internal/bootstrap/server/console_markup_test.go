//go:build browser

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// markup is what a producer or a worker could write into a task to get at
// whoever looks at it: the token of an operator opens more than theirs.
const markup = `<img src=x onerror=window.hacked=1>`

// seedMarkup stores a task and a schedule with markup for a name. The API
// refuses such names, and a release that had no rule for them did not.
func seedMarkup(t *testing.T, cfg *config.Config) {
	t.Helper()
	suiteData(t, cfg, func(db *pebblestore.DB, repo *pebblestore.TaskRepository) {
		for range 2 {
			if _, err := repo.Enqueue(t.Context(), markup, `{}`, 0, "", 1, "", "", "", time.Time{}, consoleTenant); err != nil {
				t.Fatalf("seed the task: %v", err)
			}
		}
		id := schedule.PhysicalID(consoleTenant, markup)
		raw, err := json.Marshal(schedule.Schedule{
			ScheduleID: id, TenantID: consoleTenant, Name: markup, Version: 1,
			Spec: schedule.Spec{Cron: "0 3 * * *", Command: markup, Paused: true},
		})
		if err == nil {
			err = db.Set([]byte("codeq/admin/schedules/"+id), raw)
		}
		if err != nil {
			t.Fatalf("seed the schedule: %v", err)
		}
	})
}

// markedTasks makes a task in every state with markup wherever the API takes a
// text, and returns their IDs.
func (w *consoleWorld) markedTasks(queue string) []string {
	worker := w.workerToken(consoleTenant, markup)
	make1 := func() string {
		return w.create(queue, map[string]any{
			keyMaxAttempts: 1, keyMetadata: map[string]string{"customer": markup},
			keyPayload: jsonText(`{"note": "` + markup + `", "turned": "a` + "\u202e" + `b", "id": 12345678901234567890}`),
		})
	}
	act := func(id, action string, body map[string]any) {
		w.expect(w.call(http.MethodPost, pathTasks+"/"+id+"/"+action, worker, body), http.StatusOK, "", action)
	}
	claimed := func() string {
		id := make1()
		r := w.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{queue}, "leaseSeconds": 600})
		w.expect(r, http.StatusOK, "", "claim")
		return id
	}
	failed := claimed()
	act(failed, "nack", map[string]any{keyDelay: 0, keyReason: markup})
	completed := claimed()
	act(completed, "result", map[string]any{
		keyStatus: statusCompleted, keyResult: map[string]any{markup: markup},
		"artifacts": []map[string]any{{"name": markup, "url": "javascript:window.hacked=1"}},
	})
	running := claimed()
	act(running, "progress", map[string]any{keyProgress: map[string]any{"step": markup}})
	cancelled := make1()
	w.expect(w.call(http.MethodPost, pathCancel(cancelled), w.admin(), map[string]any{keyReason: markup}), http.StatusOK, "", "cancel")
	return []string{failed, completed, running, cancelled, make1()}
}

func TestConsoleShowsMarkupAsText(t *testing.T) {
	w := newConsoleWorld(t, func(cfg *config.Config) { seedMarkup(t, cfg) })
	// The document of the API has the rule of today for the command of a schedule, also
	// where it describes an answer. One that was stored before v0.6.0 can break it, so
	// these answers go to the page without being held to the document.
	old := func(rw http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasPrefix(r.URL.Path, pathAdmin+"/schedules"):
			w.engine.ServeHTTP(rw, r)
		case r.URL.Path == pathCallbacks:
			// Some of the error is up to whoever answers for the webhook.
			rw.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(rw, `{"callbacks": [{"id": %[1]q, "type": %[1]q, "state": "failed", "taskId": %[1]q, "command": %[1]q, "webhook": %[1]q, "lastError": %[1]q, "attempts": 1}]}`, markup)
		default:
			return false
		}
		return true
	}
	w.meddle.Store(&old)
	const queue = "browser-markup"
	ids := w.markedTasks(queue)
	dead := w.call(http.MethodPost, pathClaim, w.workerToken(consoleTenant, markup), map[string]any{keyCommands: []string{markup}})
	w.expect(dead, http.StatusOK, "", "claim under the old name")
	w.expect(w.call(http.MethodPost, pathTasks+"/"+dead.body[keyID].(string)+"/nack", w.workerToken(consoleTenant, markup), map[string]any{keyDelay: 0, keyReason: markup}),
		http.StatusOK, "", "nack under the old name")

	token := w.scopedToken(consoleTenant, []string{auth.ScopeAdmin, markup}, []string{markup}, func(claims map[string]any) {
		claims[claimSubject], claims["email"] = markup, markup
	})
	w.expect(w.call(http.MethodPost, pathAdminQueues+"/"+queue+"/pause", token, map[string]any{keyReason: markup}), http.StatusOK, "", "pause")
	trail := w.call(http.MethodGet, pathAudit+"?action=queue.pause", token, nil)
	w.expect(trail, http.StatusOK, "", "the audit trail")
	pause := trail.body["records"].([]any)[0].(map[string]any)

	const topic = "browser-marked"
	policy := map[string]any{"priorityTiers": []int{0}, keyMaxAttempts: 1}
	w.expect(w.call(http.MethodPut, topicPath(topic), w.admin(), policy), http.StatusCreated, "", "create the topic")
	policy["filter"] = map[string]any{keyMetadata: map[string]string{"customer": markup}}
	w.expect(w.call(http.MethodPut, subscriptionPath(topic, "one"), w.admin(), policy), http.StatusCreated, "", "subscribe")

	marked := url.QueryEscape(markup)
	addresses := []string{
		"callbacks", "callbacks?state=pending", "topics?name=" + topic, "topics?name=" + topic + "&subscription=one",
		"topics?name=" + topic + "&subscription=" + marked, "topics?name=" + topic + "&subscription=" + marked + "&edit=1",
		"queues", "queues?filter=" + marked, "queues?name=" + marked, "queues?name=" + queue,
		"tasks?queue=" + marked + "&state=ready", "tasks?id=" + marked,
		"tasks?queue=" + queue + "&state=ready&metadata.customer=" + marked,
		"dead-letters", "dead-letters?queue=" + marked, "dead-letters?queue=" + queue,
		"schedules", "schedules?name=" + marked, "schedules?name=" + marked + "&edit=1",
		"topics?name=" + marked, "topics?name=" + marked + "&edit=1",
		"audit", "audit?actor=" + marked, "audit?" + url.Values{keyID: {pause[keyID].(string)}, "at": {pause["at"].(string)}}.Encode(),
	}
	for _, state := range []string{"ready", "inProgress", "completed", "cancelled"} {
		addresses = append(addresses, "tasks?queue="+queue+"&state="+state)
	}
	for _, id := range ids {
		addresses = append(addresses, "tasks?id="+id)
	}
	page := w.open(token, "")
	page.click("button", "Tenant "+consoleTenant)
	w.expectOnlyText(page, "the menu", markup)
	for _, address := range addresses {
		page.open(w.base + "/console/" + address)
		w.expectOnlyText(page, address, markup)
	}
	page.open(w.base + "/console/" + url.PathEscape(markup))
	w.expectOnlyText(page, "a view of that name", url.PathEscape(markup))

	page.open(w.base + "/console/tasks?id=" + ids[0])
	// A character that turns the text after it is shown as its code, and a number
	// keeps all of its digits.
	page.shows(`"turned": "a\u{202e}b"`)
	page.shows(`"id": 12345678901234567890`)
}

// expectOnlyText waits for the text to be on the page, or in its first field, and
// looks for anything that a browser would have made of the markup.
func (w *consoleWorld) expectOnlyText(page *chromePage, where, text string) {
	w.t.Helper()
	page.until(where+" to show the text", fmt.Sprintf(
		"[document.body.innerText, document.querySelector('input:not([type=checkbox])')?.value].some((shown) => shown?.includes(%s))", jsString(text)))
	page.quiet()
	var made string
	page.eval(`window.hacked ? 'the script ran' : [...document.querySelectorAll('img, iframe, style, script:not([src]), [style], [onerror], a[href^="javascript:"]')].map((e) => e.outerHTML).join()`, &made)
	if made != "" {
		w.t.Errorf("%s: the page has made something of the markup: %s", where, made)
	}
}

// The policy of the page is the second line of defense: the browser refuses what
// a mistake in the script would try.
func TestConsoleKeepsToItsPolicyInABrowser(t *testing.T) {
	w := newConsoleWorld(t)
	elsewhere := strings.Replace(w.base, "127.0.0.1", "localhost", 1)
	if elsewhere == w.base {
		t.Fatalf("no other origin leads to %s", w.base)
	}
	page := w.browser.page(t)
	page.open(w.base + "/console/")
	for name, attempt := range map[string]string{
		"markup out of a text":        `document.body.innerHTML = '<b>text</b>';`,
		"a script out of a text":      `document.createElement('script').textContent = 'window.hacked = 1';`,
		"a listener out of a text":    `document.body.setAttribute('onclick', 'window.hacked = 1');`,
		"a request to another origin": fmt.Sprintf(`await fetch(%q);`, elsewhere+"/version"),
	} {
		var outcome string
		page.eval(`(async () => { try { `+attempt+` return 'done'; } catch (e) { return e.name; } })()`, &outcome)
		if outcome != "TypeError" {
			t.Errorf("%s: %s, want the browser to refuse it", name, outcome)
		}
	}
	if len(page.complaints()) == 0 {
		t.Error("the browser refused without a word, so the other tests would not notice a mistake of the script")
	}
	// The same attempts work where no policy forbids them.
	if r := w.call(http.MethodGet, "/version", w.admin(), nil); r.status != http.StatusOK {
		t.Errorf("GET /version = %d; the request to another origin has to be one that is there", r.status)
	}
}
