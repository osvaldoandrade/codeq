//go:build browser

package console

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// markup is what a producer or a worker could write into a task to get at
// whoever looks at it: the token of an operator opens more than theirs.
const markup = `<img src=x onerror=window.hacked=1>`

// oldName is the legal name of a queue and of a schedule that the page sees as markup. The
// API refuses such names, and a release that had no rule for them did not, so a store can have
// them still.
const oldName = "browser-old-name"

// withOldNames changes oldName into markup on its way to the page, and back on its way to the
// server. It returns an answer of its own for the callbacks: some of their errors are up to
// whoever answers for the webhook.
func (w *consoleWorld) withOldNames() {
	encoded, _ := json.Marshal(markup)
	shown := bytes.Trim(encoded, `"`)
	w.Node.Meddle(func(rw http.ResponseWriter, r *http.Request, next http.Handler) {
		switch {
		case !strings.HasPrefix(r.URL.Path, "/v1/"):
			next.ServeHTTP(rw, r)
			return
		case r.URL.Path == "/v1/codeq/admin/callbacks":
			rw.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(rw, `{"callbacks": [{"id": %[1]q, "type": %[1]q, "state": "failed", "taskId": %[1]q, "command": %[1]q, "webhook": %[1]q, "lastError": %[1]q, "attempts": 1}]}`, markup)
			return
		}
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = strings.ReplaceAll(r.URL.Path, markup, oldName), ""
		answer := httptest.NewRecorder()
		next.ServeHTTP(answer, r)
		maps.Copy(rw.Header(), answer.Header())
		rw.Header().Del("Content-Length")
		rw.WriteHeader(answer.Code)
		_, _ = rw.Write(bytes.ReplaceAll(answer.Body.Bytes(), []byte(oldName), shown))
	})
}

// markedTasks makes a task in every state with markup wherever the API takes a
// text, and returns their IDs.
func (w *consoleWorld) markedTasks(queue string) []string {
	worker := w.WorkerToken(consoleTenant, markup)
	make1 := func() string {
		return w.create(queue, map[string]any{
			"maxAttempts": 1, "metadata": map[string]string{"customer": markup},
			"payload": jsonText(`{"note": "` + markup + `", "turned": "a` + "\u202e" + `b", "id": 12345678901234567890}`),
		})
	}
	act := func(id, action string, body map[string]any) {
		w.Expect(w.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/"+action, worker, body), http.StatusOK, "", action)
	}
	claimed := func() string {
		id := make1()
		r := w.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{queue}, "leaseSeconds": 600})
		w.Expect(r, http.StatusOK, "", "claim")
		return id
	}
	failed := claimed()
	act(failed, "nack", map[string]any{"delaySeconds": 0, "reason": markup})
	completed := claimed()
	act(completed, "result", map[string]any{
		"status": "COMPLETED", "result": map[string]any{markup: markup},
		"artifacts": []map[string]any{{"name": markup, "url": "javascript:window.hacked=1"}},
	})
	running := claimed()
	act(running, "progress", map[string]any{"progress": map[string]any{"step": markup}})
	cancelled := make1()
	w.Expect(w.Call(http.MethodPost, "/v1/codeq/tasks/"+cancelled+"/cancel", w.admin(), map[string]any{"reason": markup}), http.StatusOK, "", "cancel")
	return []string{failed, completed, running, cancelled, make1()}
}

func TestConsoleShowsMarkupAsText(t *testing.T) {
	t.Parallel()
	w := newConsoleWorld(t)
	for range 2 {
		w.create(oldName, map[string]any{"maxAttempts": 1})
	}
	w.Expect(w.Call(http.MethodPut, "/v1/codeq/admin/schedules/"+oldName, w.admin(), map[string]any{"cron": "0 3 * * *", "command": oldName, "paused": true}),
		http.StatusCreated, "", "create the schedule")
	const queue = "browser-markup"
	ids := w.markedTasks(queue)
	dead := w.Call(http.MethodPost, "/v1/codeq/tasks/claim", w.WorkerToken(consoleTenant, markup), map[string]any{"commands": []string{oldName}})
	w.Expect(dead, http.StatusOK, "", "claim under the old name")
	w.Expect(w.Call(http.MethodPost, "/v1/codeq/tasks/"+dead.Body["id"].(string)+"/nack", w.WorkerToken(consoleTenant, markup), map[string]any{"delaySeconds": 0, "reason": markup}),
		http.StatusOK, "", "nack under the old name")

	token := w.ScopedToken(consoleTenant, []string{"codeq:admin", markup}, []string{markup}, func(claims map[string]any) {
		claims["sub"], claims["email"] = markup, markup
	})
	w.Expect(w.Call(http.MethodPost, "/v1/codeq/admin/queues/"+queue+"/pause", token, map[string]any{"reason": markup}), http.StatusOK, "", "pause")
	trail := w.Call(http.MethodGet, "/v1/codeq/admin/audit?action=queue.pause", token, nil)
	w.Expect(trail, http.StatusOK, "", "the audit trail")
	pause := trail.Body["records"].([]any)[0].(map[string]any)

	const topic = "browser-marked"
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1}
	w.Expect(w.Call(http.MethodPut, "/v1/codeq/admin/topics/"+topic, w.admin(), policy), http.StatusCreated, "", "create the topic")
	policy["filter"] = map[string]any{"metadata": map[string]string{"customer": markup}}
	w.Expect(w.Call(http.MethodPut, "/v1/codeq/admin/topics/"+topic+"/subscriptions/one", w.admin(), policy), http.StatusCreated, "", "subscribe")

	w.withOldNames()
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
		"audit", "audit?actor=" + marked, "audit?" + url.Values{"id": {pause["id"].(string)}, "at": {pause["at"].(string)}}.Encode(),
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
		page.open(w.Base + "/console/" + address)
		w.expectOnlyText(page, address, markup)
	}
	page.open(w.Base + "/console/" + url.PathEscape(markup))
	w.expectOnlyText(page, "a view of that name", url.PathEscape(markup))

	page.open(w.Base + "/console/tasks?id=" + ids[0])
	// A character that turns the text after it is shown as its code, and a number
	// keeps all of its digits.
	page.shows(`"turned": "a\u{202e}b"`)
	page.shows(`"id": 12345678901234567890`)
}

// expectOnlyText waits for the text to be on the page, or in its first field, and
// looks for anything that a browser would have made of the markup.
func (w *consoleWorld) expectOnlyText(page *chromePage, where, text string) {
	w.T.Helper()
	page.until(where+" to show the text", fmt.Sprintf(
		"[document.body.innerText, document.querySelector('input:not([type=checkbox])')?.value].some((shown) => shown?.includes(%s))", jsString(text)))
	page.quiet()
	var made string
	page.eval(`window.hacked ? 'the script ran' : [...document.querySelectorAll('img, iframe, style, script:not([src]), [style], [onerror], a[href^="javascript:"]')].map((e) => e.outerHTML).join()`, &made)
	if made != "" {
		w.T.Errorf("%s: the page has made something of the markup: %s", where, made)
	}
}

// The policy of the page is the second line of defense: the browser refuses what
// a mistake in the script would try.
func TestConsoleKeepsToItsPolicyInABrowser(t *testing.T) {
	t.Parallel()
	w := newConsoleWorld(t)
	elsewhere := strings.Replace(w.Base, "127.0.0.1", "localhost", 1)
	if elsewhere == w.Base {
		t.Fatalf("no other origin leads to %s", w.Base)
	}
	page := w.browser.page(t)
	page.open(w.Base + "/console/")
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
	if r := w.Call(http.MethodGet, "/version", w.admin(), nil); r.Status != http.StatusOK {
		t.Errorf("GET /version = %d; the request to another origin has to be one that is there", r.Status)
	}
}
