//go:build browser

package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The tests in this file use the web console the way a person does, with a real
// browser in front of a real server (make test-browser). They need a browser on
// the machine, so they have a build tag.

const consoleTenant = isoTenantA

// consoleWorld is a server with the console, and a browser in front of it.
type consoleWorld struct {
	*bindingSuite
	browser *chrome
	// meddle, when it is set, sees each request first and says whether it has
	// answered it.
	meddle atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]
}

func newConsoleWorld(t *testing.T, prepare ...func(cfg *config.Config)) *consoleWorld {
	t.Helper()
	w := &consoleWorld{}
	w.bindingSuite = newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.Console.Enabled = true
		// A topic with an absolute deadline asks for it.
		durable(cfg)
		for _, change := range prepare {
			change(cfg)
		}
	})
	// It stands in front of what holds the answers to the document of the API,
	// because an answer of instead can be the one of a proxy, or none.
	front := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if answered := w.meddle.Load(); answered == nil || !(*answered)(rw, r) {
			w.checked.ServeHTTP(rw, r)
		}
	}))
	t.Cleanup(front.Close)
	w.base = front.URL
	w.browser = startChrome(t)
	return w
}

// instead lets answer handle the requests that match, until the test ends or it
// is called again.
func (w *consoleWorld) instead(method, suffix string, answer http.HandlerFunc) {
	w.t.Helper()
	meddle := func(rw http.ResponseWriter, r *http.Request) bool {
		if r.Method != method || !strings.HasSuffix(r.URL.Path, suffix) {
			return false
		}
		answer(rw, r)
		return true
	}
	w.meddle.Store(&meddle)
	w.t.Cleanup(w.asUsual)
}

func (w *consoleWorld) asUsual() { w.meddle.Store(nil) }

// open opens an address of the console, such as "queues?name=mail", and signs in.
// Whatever the test does then, at its end the page must have talked to the server
// alone, kept the token out of every address and made no mistake.
func (w *consoleWorld) open(token, address string) *chromePage {
	w.t.Helper()
	page := w.browser.page(w.t)
	t := w.t
	t.Cleanup(func() {
		for _, request := range page.requests() {
			_, target, _ := strings.Cut(request, " ")
			// Chrome draws the sign of an input for a time with an address that goes
			// nowhere.
			if strings.HasPrefix(target, "data:") {
				continue
			}
			if !strings.HasPrefix(target, w.base+"/") || strings.Contains(target, token) {
				t.Errorf("the page sent %s; want requests to %s, without the token in the address", request, w.base)
			}
		}
		if complaints := page.complaints(); len(complaints) > 0 {
			t.Errorf("the browser complained: %q", complaints)
		}
	})
	page.open(w.base + "/console/" + address)
	w.signIn(page, token)
	return page
}

func (w *consoleWorld) signIn(page *chromePage, token string) {
	page.fill("Bearer token", token)
	page.click("button", "Sign in")
	page.shows("Tenant " + consoleTenant)
}

func (w *consoleWorld) admin() string { return w.adminToken(consoleTenant) }

// create makes a ready task and returns its ID.
func (w *consoleWorld) create(command string, fields ...map[string]any) string {
	body := map[string]any{keyCommand: command, keyPayload: map[string]any{"order": 7}}
	for _, more := range fields {
		for name, value := range more {
			body[name] = value
		}
	}
	r := w.call(http.MethodPost, pathTasks, w.producerToken(consoleTenant), body)
	w.expect(r, http.StatusAccepted, "", "create "+command)
	return r.body[keyID].(string)
}

// claimNext lets a worker take the next task of a queue and returns its ID.
func (w *consoleWorld) claimNext(command string) string {
	r := w.call(http.MethodPost, pathClaim, w.workerToken(consoleTenant, "worker-1"), map[string]any{keyCommands: []string{command}, "leaseSeconds": 600})
	w.expect(r, http.StatusOK, "", "claim "+command)
	return r.body[keyID].(string)
}

// fail makes a dead letter with the error reason and returns its ID.
func (w *consoleWorld) fail(command, reason string, fields ...map[string]any) string {
	id := w.create(command, append(fields, map[string]any{keyMaxAttempts: 1})...)
	w.failNext(command, id, reason)
	return id
}

// failNext lets a worker take the next task of a queue, which has to be the one with
// this ID, and give it back with the error reason.
func (w *consoleWorld) failNext(command, id, reason string) {
	if got := w.claimNext(command); got != id {
		w.t.Fatalf("claimed %s, want %s", got, id)
	}
	r := w.call(http.MethodPost, pathTasks+"/"+id+"/nack", w.workerToken(consoleTenant, "worker-1"), map[string]any{keyDelay: 0, keyReason: reason})
	w.expect(r, http.StatusOK, "", "nack")
}

func (w *consoleWorld) task(id string) map[string]any {
	r := w.call(http.MethodGet, pathTasks+"/"+id, w.admin(), nil)
	w.expect(r, http.StatusOK, "", "read "+id)
	return r.body
}

func (w *consoleWorld) queue(command string) map[string]any {
	r := w.call(http.MethodGet, pathAdminQueues+"/"+command, w.admin(), nil)
	w.expect(r, http.StatusOK, "", "statistics of "+command)
	return r.body
}

// withDeadlines makes a topic whose tasks have an absolute deadline.
func (w *consoleWorld) withDeadlines(topic string) {
	policy := map[string]any{"priorityTiers": []int{0}, keyMaxAttempts: 3, "retentionSeconds": 600, "absoluteExpiry": true}
	w.expect(w.call(http.MethodPut, pathAdmin+"/topics/"+topic, w.admin(), policy), http.StatusCreated, "", "create the topic "+topic)
}

// buttons returns the labels of everything on the screen that changes something:
// the buttons outside the header, without the ones that refresh, copy and filter.
func buttons(page *chromePage) string {
	var labels string
	page.eval(`[...document.querySelectorAll('main button, main a.button')]
		.map((b) => b.getAttribute('aria-label') ?? b.textContent.trim())
		.filter((label) => !/^(Refresh|Filter|Open|List|Copy .*)$/.test(label)).join(', ')`, &labels)
	return labels
}

// navigation returns the views that the console offers.
func navigation(page *chromePage) string {
	var views string
	page.eval("[...document.querySelectorAll('#views a')].filter((a) => a.checkVisibility()).map((a) => a.textContent).join(', ')", &views)
	return views
}

// asked returns what the page has asked the API for.
func asked(page *chromePage) []string {
	return slices.DeleteFunc(page.requests(), func(request string) bool { return !strings.Contains(request, "/v1/") })
}

func TestConsoleInABrowser(t *testing.T) {
	w := newConsoleWorld(t, tellsReceivers(2))
	for _, step := range []struct {
		name string
		run  func(*consoleWorld)
	}{
		{"sign in and out", (*consoleWorld).signInAndOut},
		{"pause and resume a queue", (*consoleWorld).pauseAndResume},
		{"requeue a failed task", (*consoleWorld).requeueAFailedTask},
		{"requeue all dead letters", (*consoleWorld).requeueAll},
		{"a token that only reads", (*consoleWorld).readOnly},
		{"what is destroyed has to be typed", (*consoleWorld).typedConfirmation},
		{"errors", (*consoleWorld).errors},
		{"a change whose outcome nobody knows", (*consoleWorld).openOutcome},
		{"a token that ends", (*consoleWorld).refusedLater},
		{"the list of queues", (*consoleWorld).listOfQueues},
		{"lists refresh", (*consoleWorld).liveLists},
		{"the way back", (*consoleWorld).theWayBack},
		{"keyboard only", (*consoleWorld).keyboardOnly},
		{"callbacks", (*consoleWorld).callbacks},
		{"schedules", (*consoleWorld).schedules},
		{"topics", (*consoleWorld).topics},
		{"subscriptions", (*consoleWorld).subscriptions},
		{"metadata and pages", (*consoleWorld).filterAndPages},
		{"pages of topics and schedules", (*consoleWorld).catalogPages},
		{"audit", (*consoleWorld).audit},
		{"cluster", (*consoleWorld).cluster},
	} {
		t.Run(step.name, func(t *testing.T) {
			w.t = t
			step.run(w)
		})
	}
}

func (w *consoleWorld) signInAndOut() {
	id := w.create("sign-in")
	page := w.browser.page(w.t)
	address := w.base + "/console/tasks?id=" + id
	page.open(address)
	page.fill("Bearer token", "two words")
	page.press("Enter")
	page.shows("This is not one token")
	page.fill("Bearer token", "nonsense")
	page.press("Enter")
	page.shows("The server does not accept this token")
	page.shows("unauthorized")
	token := w.admin()
	page.fill("Bearer token", "Bearer "+token)
	page.press("Enter")
	// The address was kept, so the task is there.
	page.until("the task", "document.querySelector('h1').innerText.trim() === "+fmt.Sprintf("%q", id))
	var kept struct {
		Address, Cookie, Local string
		Session                []string
	}
	page.eval(`({ Address: location.href, Cookie: document.cookie, Local: JSON.stringify(localStorage), Session: Object.values(sessionStorage) })`, &kept)
	if kept.Address != address || kept.Cookie != "" || strings.Contains(kept.Local, token) || len(kept.Session) != 1 || kept.Session[0] != token {
		w.t.Errorf("after the sign-in: %+v; want the token in the session storage and nowhere else", kept)
	}

	page.open(address)
	page.shows("It waits for a worker.")

	page.click("button", "Tenant "+consoleTenant)
	page.shows("system:serviceaccount:platform:" + consoleTenant)
	page.click("button", "Sign out")
	page.until("the sign-in", "document.title.startsWith('Sign in') && sessionStorage.length === 0 && document.querySelector('#views').hidden")
	page.open(address)
	page.until("the sign-in after a reload", "document.querySelector('input[type=password]')")
}

func (w *consoleWorld) pauseAndResume() {
	w.create("browser-pause")
	page := w.open(w.admin(), "")
	page.until("the first view", "location.pathname === '/console/queues'")
	page.click("a", "browser-pause")
	page.click("button", "Pause …")
	page.write("INC-1 <b>bold</b>")
	page.press("Enter")
	page.shows("Paused browser-pause.")
	page.shows("“INC-1 <b>bold</b>”")
	if stats := w.queue("browser-pause"); stats["paused"] != true || stats["pauseReason"] != "INC-1 <b>bold</b>" {
		w.t.Errorf("after the pause: %v", stats)
	}
	page.click("button", "Resume")
	page.shows("Resumed browser-pause.")
	page.until("the button to pause", "[...document.querySelectorAll('button')].some((b) => b.textContent === 'Pause …')")
	if stats := w.queue("browser-pause"); stats["paused"] != false {
		w.t.Errorf("after the resume: %v", stats)
	}
}

func (w *consoleWorld) requeueAFailedTask() {
	id := w.fail("browser-failed", "no such customer")
	page := w.open(w.admin(), "")
	page.click("nav a", "Dead letters")
	page.shows("no such customer")
	page.click("a", "browser-failed")
	page.click("a", id)
	page.shows("It is a dead letter")
	page.shows("Given back as failed")
	page.click("button", "Requeue")
	page.shows("Requeued " + id)
	page.shows("It waits for a worker.")
	if task := w.task(id); task[keyStatus] != "PENDING" {
		w.t.Errorf("after the requeue: %v", task)
	}
}

func (w *consoleWorld) requeueAll() {
	first, second := w.fail("browser-all", "first"), w.fail("browser-all", "second")
	page := w.open(w.admin(), "dead-letters?queue=browser-all")
	// One of them by its own button: the row says so and stays where it is.
	row := fmt.Sprintf(`document.querySelector('[data-key="%s"]')`, first)
	requeue := func() {
		page.click("button", "Requeue "+first)
		page.until("the row to say so", row+"?.innerText.includes('Requeued')")
	}
	requeue()
	// It fails once more while the page is open.
	w.failNext("browser-all", first, "once more")
	page.until("the button to be back", row+"?.querySelector('button[aria-label^=Requeue]')")
	requeue()
	page.click("button", "Requeue all …")
	page.click("dialog button", "Requeue all of them")
	page.shows("Requeued 1 task of browser-all.")
	if stats := w.queue("browser-all"); stats["dlq"] != 0.0 || stats["ready"] != 2.0 {
		w.t.Errorf("after all were requeued: %v", stats)
	}
	if task := w.task(second); task[keyStatus] != "PENDING" {
		w.t.Errorf("after all were requeued: %v", task)
	}
}

func (w *consoleWorld) readOnly() {
	failed, waiting := w.fail("browser-read", "boom"), w.create("browser-read")
	token := w.scopedToken(consoleTenant, []string{auth.ScopeQueuesRead}, nil)
	page := w.open(token, "queues?name=browser-read")
	page.shows("Next to be claimed")
	if views := navigation(page); views != "Queues, Tasks, Dead letters, Topics, Audit" {
		w.t.Errorf("the navigation offers %q", views)
	}
	w.expect(w.call(http.MethodPut, pathAdmin+"/topics/browser-read", w.admin(), map[string]any{"priorityTiers": []int{0}, keyMaxAttempts: 3}), http.StatusCreated, "", "create the topic")
	for _, address := range []string{
		"queues?name=browser-read", "tasks?id=" + failed, "tasks?id=" + waiting,
		"dead-letters?queue=browser-read", "tasks?queue=browser-read&state=ready",
		"topics?name=browser-read", "topics?name=browser-read&edit=1", "topics?name=browser-none", "topics",
	} {
		page.open(w.base + "/console/" + address)
		page.until("what "+address+" shows", "document.querySelector('.updated')?.textContent.startsWith('Updated')")
		if found := buttons(page); found != "" {
			w.t.Errorf("%s has the buttons %s for a token that only reads", address, found)
		}
	}
	// The last view was the list of topics.
	page.click("a", "browser-read")
	page.shows("What administrators did")
	page.open(w.base + "/console/schedules")
	page.shows("This view takes a token with the scope codeq:schedules:manage, and yours does not hold it.")

	// The API does not rely on the console for it.
	for _, change := range []struct{ method, path string }{
		{http.MethodPost, pathAdminQueues + "/browser-read/pause"},
		{http.MethodPost, pathAdminQueues + "/browser-read/purge?state=ready"},
		{http.MethodPost, pathAdminQueues + "/browser-read/dlq/requeue"},
		{http.MethodPost, pathAdmin + "/tasks/" + failed + "/requeue"},
		{http.MethodDelete, pathAdmin + "/tasks/" + failed},
		{http.MethodPut, pathAdmin + "/topics/browser-read"},
	} {
		w.expect(w.call(change.method, change.path, token, nil), http.StatusForbidden, "forbidden", change.method+" "+change.path)
	}
}

func (w *consoleWorld) typedConfirmation() {
	const locked = "document.querySelector('dialog button.danger').disabled"
	first := w.create("browser-purge")
	w.create("browser-purge")
	w.create("browser-purge")
	page := w.open(w.admin(), "tasks?id="+first)

	page.click("button", "Cancel …")
	page.until("the button to be locked", locked)
	page.fill("Type "+first+" to confirm", first)
	page.press("Enter")
	page.shows("Cancelled " + first)
	if task := w.task(first); task[keyStatus] != "CANCELLED" {
		w.t.Errorf("after the cancel: %v", task)
	}

	page.click("button", "Delete …")
	page.fill("Type "+first+" to confirm", "another word")
	page.until("the button to be locked", locked)
	page.fill("Type "+first+" to confirm", first)
	page.click("dialog button", "Delete the task")
	page.shows("Deleted " + first)
	w.expect(w.call(http.MethodGet, pathTasks+"/"+first, w.admin(), nil), http.StatusNotFound, "task_not_found", "the deleted task")

	page.open(w.base + "/console/queues?name=browser-purge")
	page.click("button", "Purge …")
	page.until("the button to be locked", locked)
	page.fill("Type browser-purge to confirm", "browser-purge")
	page.click("dialog button", "Delete the tasks")
	page.shows("Deleted 2 tasks of browser-purge.")
	if stats := w.queue("browser-purge"); stats["ready"] != 0.0 {
		w.t.Errorf("after the purge: %v", stats)
	}

	// What cannot be taken back is in the audit trail.
	for action, target := range map[string]string{"task.cancel": first, "task.delete": first, "queue.purge": "browser-purge"} {
		trail := w.call(http.MethodGet, pathAudit+"?action="+action+"&target="+target, w.admin(), nil)
		w.expect(trail, http.StatusOK, "", "the audit trail")
		if records := trail.body["records"].([]any); len(records) != 1 {
			w.t.Errorf("the audit trail has %d records of %s for %s; want 1: %s", len(records), action, target, trail.raw)
		}
	}
}

// refuse answers like the API does (docs/errors.md).
func refuse(status int, code, message string) http.HandlerFunc {
	return func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.Header().Set("X-Request-Id", "request-"+code)
		rw.Header().Set("Retry-After", "3")
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(map[string]string{"error": code, "message": message})
	}
}

// hangUp ends the connection without an answer.
func hangUp(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func (w *consoleWorld) errors() {
	w.create("browser-errors")
	w.instead(http.MethodGet, "/queues/browser-errors", refuse(http.StatusServiceUnavailable, "leader_unavailable", "no leader is known"))
	page := w.open(w.admin(), "queues?name=browser-errors")
	page.shows("The server could not answer")
	page.shows("No leader is known. Try again in 3 s.")
	page.shows("Code leader_unavailable, request request-leader_unavailable")
	w.asUsual()
	page.click("button", "Try again")
	page.shows("Next to be claimed")

	// What is there stays when a refresh fails, and is marked as old.
	w.instead(http.MethodGet, "/queues/browser-errors", hangUp)
	page.click("button", "Refresh")
	page.shows("The server does not answer")
	page.shows("Not updated since")
	page.shows("Next to be claimed")
	w.asUsual()
	page.click("button", "Try again")
	page.until("the message to go", "document.querySelector('#messages').textContent === '' && document.querySelector('.updated').textContent.startsWith('Updated')")

	// A refusal of a change stays in the dialog, where it can be tried again.
	w.instead(http.MethodPost, "/pause", refuse(http.StatusForbidden, "forbidden", "the token has no scope codeq:queues:manage"))
	page.click("button", "Pause …")
	page.press("Enter")
	page.shows("This token may not do that")
	page.shows("The token has no scope codeq:queues:manage. Nothing was changed.")
	w.instead(http.MethodPost, "/pause", refuse(http.StatusServiceUnavailable, "leader_unavailable", "no leader is known"))
	page.press("Enter")
	page.shows("The server cannot do this now")
	page.shows("No leader is known. Nothing was changed. Try again in 3 s.")
	w.asUsual()
	page.click("dialog button", "Pause")
	page.shows("Paused browser-errors.")
}

func (w *consoleWorld) openOutcome() {
	const doubt = "Nobody knows whether this happened"
	w.create("browser-outcome")
	page := w.open(w.admin(), "queues?name=browser-outcome")
	for name, answer := range map[string]http.HandlerFunc{
		"an outcome the server does not know": refuse(http.StatusGatewayTimeout, "outcome_unknown", "the outcome is unknown"),
		"no answer":                           hangUp,
		"an answer of a proxy": func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Type", "text/html")
			rw.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(rw, "<h1>Bad gateway</h1>")
		},
	} {
		w.instead(http.MethodPost, "/pause", answer)
		page.click("button", "Pause …")
		page.press("Enter")
		page.until(name, "document.querySelector('dialog')?.innerText.includes('"+doubt+"')")
		page.press("Escape")
		page.until("the dialog to close", "!document.querySelector('dialog')")
	}
}

func (w *consoleWorld) refusedLater() {
	w.create("browser-refused")
	page := w.open(w.admin(), "queues?name=browser-refused")
	page.shows("Next to be claimed")
	// Everything that was read with the old token is gone, and the address stays.
	w.instead(http.MethodGet, "/queues/browser-refused", refuse(http.StatusUnauthorized, "unauthorized", "the token has expired"))
	page.click("button", "Refresh")
	page.shows("The server does not accept this token")
	page.shows("The token has expired.")
	page.until("the data to be gone", "!document.body.innerText.includes('Next to be claimed') && sessionStorage.length === 0")
	w.asUsual()
	w.signIn(page, w.admin())
	page.shows("Next to be claimed")
}

func (w *consoleWorld) listOfQueues() {
	w.create("browser-list-a")
	w.expect(w.call(http.MethodPost, pathAdminQueues+"/browser-list-b/pause", w.admin(), nil), http.StatusOK, "", "pause")
	// The word for the state says whether the next task has waited for ten seconds, which
	// a page can take to open. So the server tells another time here with each answer.
	waits := func(wait time.Duration) {
		w.instead(http.MethodGet, "/queues/browser-list-a/tasks", func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(rw, `{"tasks":[{"id":"next","command":"browser-list-a","createdAt":%q}]}`, time.Now().Add(-wait).UTC().Format(time.RFC3339Nano))
		})
	}
	waits(0)
	page := w.open(w.admin(), "queues?filter=browser-list")
	row := func(name, text string) string {
		return fmt.Sprintf(`document.querySelector('[data-key="%s"]')?.innerText.includes('%s')`, name, text)
	}
	page.until("a task that is new", row("browser-list-a", "Just arrived"))
	waits(time.Minute)
	page.click("button", "Refresh")
	page.until("a task that no worker takes", row("browser-list-a", "No worker"))
	w.asUsual()
	page.until("the paused queue without a task", row("browser-list-b", "Paused"))
	w.create("browser-list-c")
	page.until("a queue that is new", row("browser-list-c", "Just arrived")+" || "+row("browser-list-c", "No worker"))

	// The filter works with what is there, and nothing asks for the queues again.
	page.click("input[type=checkbox]", "")
	page.quiet()
	before := len(asked(page))
	page.fill("Filter by name", "list-c")
	page.until("the other queues to go", "document.querySelectorAll('tbody tr').length === 1")
	if wait.Poll(time.Second, func() bool { return len(asked(page)) > before }) {
		w.t.Errorf("the filter sent %q", asked(page)[before:])
	}
	page.click("input[type=checkbox]", "")

	w.instead(http.MethodGet, "/admin/queues", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		next, entry := `,"nextCursor":"second"`, `{"command":"page-%s","ready":0,"delayed":0,"inProgress":4000,"dlq":0,"paused":false}`
		cursor := r.URL.Query().Get("cursor")
		if cursor != "" {
			next = ""
		}
		_, _ = fmt.Fprintf(rw, `{"queues":[`+entry+`]%s}`, "of-"+cursor, next)
	})
	page.open(w.base + "/console/queues")
	page.until("the queues of both pages", row("page-of-", "Working")+" && "+row("page-of-second", "4,000"))
	page.shows("2 queues with 0 ready, 8,000 in progress")
}

func (w *consoleWorld) liveLists() {
	first := w.create("browser-live")
	page := w.open(w.admin(), "tasks?queue=browser-live&state=ready")
	row := func(id string) string { return fmt.Sprintf(`document.querySelector('[data-key="%s"]')`, id) }
	page.until("the first task", row(first))
	second := w.create("browser-live")
	page.until("the second task", row(second))

	// Nothing moves under a pointer that is on something to press.
	page.until("a browser that has a mouse", "matchMedia('(hover: hover)').matches")
	page.hover("a", second)
	w.expect(w.call(http.MethodDelete, pathAdmin+"/tasks/"+first, w.admin(), nil), http.StatusNoContent, "", "delete")
	page.shows("Changes wait until you move away")
	page.until("the deleted task to be there still", row(first))
	page.move(spot{X: 1, Y: 1})
	page.until("the deleted task to go", "!"+row(first))

	page.click("input[type=checkbox]", "")
	page.quiet()
	before := len(asked(page))
	third := w.create("browser-live")
	if wait.Poll(7*time.Second, func() bool { return len(asked(page)) > before }) {
		w.t.Errorf("the page asks although Live is off: %q", asked(page)[before:])
	}
	page.click("button", "Refresh")
	page.until("the third task", row(third))
	page.click("input[type=checkbox]", "")
}

func (w *consoleWorld) theWayBack() {
	ids := make([]string, 40)
	for i := range ids {
		ids[i] = w.create("browser-back")
	}
	page := w.open(w.admin(), "tasks?queue=browser-back&state=ready")
	page.look(1000, 500, "light")
	page.click("a", ids[30])
	page.until("the task", "document.querySelector('h1').innerText.trim() === "+fmt.Sprintf("%q", ids[30]))
	var at struct {
		Scroll float64
		Focus  string
		Title  string
	}
	const where = "({ Scroll: scrollY, Focus: document.activeElement.textContent.trim(), Title: document.title })"
	page.eval(where, &at)
	if at.Scroll != 0 || at.Focus != ids[30] || at.Title != ids[30]+" – codeQ" {
		w.t.Errorf("on the page of the task: %+v; want its top, the focus on the heading and the ID in the title", at)
	}
	page.eval("history.back()", nil)
	page.until("the list", "document.querySelector('h1').innerText.includes('Tasks of')")
	page.eval(where, &at)
	if at.Scroll == 0 || at.Focus != ids[30] || at.Title != "Tasks of browser-back – codeQ" {
		w.t.Errorf("back on the list: %+v; want the place and the focus it had", at)
	}
	page.eval("history.forward()", nil)
	page.until("the task again", "document.querySelector('h1').innerText.trim() === "+fmt.Sprintf("%q", ids[30]))
}

func (w *consoleWorld) keyboardOnly() {
	w.create("browser-keys")
	page := w.browser.page(w.t)
	page.open(w.base + "/console/queues?name=browser-keys")
	page.until("the sign-in to have the focus", "document.activeElement.type === 'password'")
	page.write(w.admin())
	page.press("Enter")
	page.shows("Next to be claimed")
	reach := func(text string) {
		w.t.Helper()
		focus := func() string {
			var label string
			page.eval("document.activeElement.getAttribute('aria-label') ?? document.activeElement.textContent.trim()", &label)
			return label
		}
		for range 40 {
			if focus() == text {
				var outline string
				page.eval("getComputedStyle(document.activeElement).outlineStyle", &outline)
				if outline == "none" {
					w.t.Errorf("nothing shows that %q has the focus", text)
				}
				return
			}
			page.press("Tab")
		}
		w.t.Fatalf("Tab does not reach %q; the focus is on %q", text, focus())
	}
	reach("Pause …")
	page.press("Enter")
	page.until("the dialog", "document.querySelector('dialog')?.contains(document.activeElement)")
	page.press("Escape")
	page.until("the focus to be back on the button", "document.activeElement.textContent === 'Pause …'")
	page.press(" ")
	page.until("the dialog again", "document.querySelector('dialog')?.contains(document.activeElement)")
	page.write("by keyboard")
	page.press("Enter")
	page.shows("“by keyboard”")

	page.open(w.base + "/console/queues")
	page.shows("Updated")
	reach("Skip to the content")
	page.press("Enter")
	page.until("the focus on the content", "document.activeElement.id === 'main'")
	reach("browser-keys")
	page.until("the exact time of the row", "document.activeElement.closest('tr').querySelector('.exact').checkVisibility()")
	page.press("Enter")
	page.until("the queue", "document.querySelector('h1').innerText.trim() === 'browser-keys'")
}

func (w *consoleWorld) schedules() {
	const path = pathAdmin + "/schedules/browser-cron"
	spec := map[string]any{keyCron: "0 3 * * *", keyCommand: "browser-cron", keyPayload: jsonText(`{"id": 9007199254740993}`), "catchUp": map[string]any{"policy": "all", "max": 7}}
	w.expect(w.call(http.MethodPut, path, w.admin(), spec), http.StatusCreated, "", "create the schedule")
	page := w.open(w.admin(), "schedules")
	page.click("a", "browser-cron")
	page.click("button", "Pause")
	page.shows("Paused browser-cron.")
	page.click("button", "Resume")
	page.shows("Resumed browser-cron.")
	page.click("button", "Run now …")
	page.click("dialog button", "Run now")
	page.shows("Created the task")
	page.shows("Run by hand")

	page.click("a", "Edit")
	page.fill("Rule", "every day")
	page.click("button", "Save")
	page.until("the error at its field", "document.querySelector('.field:has(> [aria-invalid]) .error') && document.activeElement.ariaInvalid === 'true'")
	page.fill("Rule", "30 4 * * *")
	page.click("button", "Save")
	page.shows("Saved browser-cron.")
	page.until("the page of the schedule", "location.search === '?name=browser-cron' && document.body.innerText.includes('30 4 * * *')")
	saved := w.call(http.MethodGet, path, w.admin(), nil)
	for _, want := range []string{`"cron":"30 4 * * *"`, `{"id":9007199254740993}`, `"catchUp":{"policy":"all","max":7}`} {
		if !strings.Contains(saved.raw, want) {
			w.t.Errorf("saved %s, want %s in it", saved.raw, want)
		}
	}

	// The topic of its queue changed after the schedule was stored.
	const refused = "browser-refused-slot"
	w.expect(w.call(http.MethodPut, pathAdmin+"/schedules/"+refused, w.admin(), map[string]any{keyCron: "@every 1s", keyCommand: refused}), http.StatusCreated, "", "create the schedule")
	w.withDeadlines(refused)
	page.open(w.base + "/console/schedules?name=" + refused)
	page.shows("The server refused its last task. The next one is due")
	page.shows("'expiresAt' is required for this topic")
	w.expect(w.call(http.MethodDelete, pathAdmin+"/schedules/"+refused, w.admin(), nil), http.StatusNoContent, "", "delete the schedule")
}

// jsonText is JSON that is sent as it is.
type jsonText string

// MarshalJSON returns the text.
func (j jsonText) MarshalJSON() ([]byte, error) { return []byte(j), nil }

func (w *consoleWorld) topics() {
	const path = pathAdmin + "/topics/browser-topic"
	w.create("browser-topic")
	page := w.open(w.admin(), "queues?name=browser-topic")
	page.click("a", "Policy of the topic")
	page.shows("There is no topic browser-topic.")
	page.click("a", "Set a policy")
	page.fill("Priorities", "0, 5, x")
	page.click("button", "Save")
	page.shows(`"x" is not a whole number.`)
	page.fill("Priorities", "5 0")
	page.fill("Tasks in progress at once", "3")
	page.click("button", "Save")
	page.shows("Saved the policy of browser-topic.")
	page.shows("at most 3 at once")
	if saved := w.call(http.MethodGet, path, w.admin(), nil); !strings.Contains(saved.raw, `"priorityTiers":[0,5]`) || !strings.Contains(saved.raw, `"maxConsumers":3`) {
		w.t.Errorf("saved %s", saved.raw)
	}

	// Somebody else is faster.
	page.click("a", "Edit")
	page.until("the form", "document.querySelector('form')")
	other := map[string]any{"priorityTiers": []int{0}, keyMaxAttempts: 9}
	w.expect(w.call(http.MethodPut, path, w.admin(), other), http.StatusOK, "", "the other change")
	page.fill("Tasks in progress at once", "4")
	page.click("button", "Save")
	page.shows("Somebody else has changed this since you opened it.")
	if saved := w.call(http.MethodGet, path, w.admin(), nil); !strings.Contains(saved.raw, `"maxAttempts":9`) {
		w.t.Errorf("the change of the other one is gone: %s", saved.raw)
	}
	page.click("button", "Save over it")
	page.until("the page of the topic", "location.search === '?name=browser-topic'")
	if saved := w.call(http.MethodGet, path, w.admin(), nil); !strings.Contains(saved.raw, `"maxConsumers":4`) {
		w.t.Errorf("saved %s", saved.raw)
	}

	// What the form has no field for stays.
	w.withDeadlines("browser-deadline")
	page.open(w.base + "/console/topics")
	page.click("tbody a", "browser-deadline")
	page.click("a", "Edit")
	page.fill("Attempts", "4")
	page.click("button", "Save")
	page.shows("Saved the policy of browser-deadline.")
	if saved := w.call(http.MethodGet, pathAdmin+"/topics/browser-deadline", w.admin(), nil); !strings.Contains(saved.raw, `"absoluteExpiry":true`) || !strings.Contains(saved.raw, `"maxAttempts":4`) {
		w.t.Errorf("saved %s", saved.raw)
	}
}

func (w *consoleWorld) filterAndPages() {
	for i := range 60 {
		w.create("browser-pages", map[string]any{keyMetadata: map[string]string{"customer": fmt.Sprintf("c&%d", i%3)}})
	}
	page := w.open(w.admin(), "tasks?queue=browser-pages&state=ready")
	rows := func(n int) string { return fmt.Sprintf("document.querySelectorAll('tbody tr').length === %d", n) }
	page.until("the first page", rows(50))
	page.click("a", "Next page")
	page.until("the second page", rows(10))
	page.fill("Metadata key", "customer")
	page.fill("Value", "c&1")
	page.press("Enter")
	page.until("the tasks of one customer", rows(20))
	var address string
	page.eval("location.search", &address)
	query, err := url.ParseQuery(strings.TrimPrefix(address, "?"))
	if err != nil || query.Get("metadata.customer") != "c&1" || query.Get("cursor") != "" {
		w.t.Errorf("the address is %s; want the filter in it and no cursor", address)
	}
	page.click("button", "Remove the filter customer=c&1")
	page.until("all tasks", rows(50))
}

// catalogPages goes through the lists of the topics and the schedules, which have a
// hundred on a page.
func (w *consoleWorld) catalogPages() {
	name := func(i int) string { return fmt.Sprintf("zz-browser-%03d", i) }
	for i := range 101 {
		w.expect(w.call(http.MethodPut, pathAdmin+"/topics/"+name(i), w.admin(), map[string]any{"priorityTiers": []int{0}, keyMaxAttempts: 3}), http.StatusCreated, "", "create a topic")
		w.expect(w.call(http.MethodPut, pathAdmin+"/schedules/"+name(i), w.admin(), map[string]any{keyCron: "@yearly", keyCommand: "browser-yearly"}), http.StatusCreated, "", "create a schedule")
	}
	page := w.open(w.admin(), "")
	for _, view := range []string{"Topics", "Schedules"} {
		page.click("nav a", view)
		page.until("a full page of "+view, "document.querySelectorAll('tbody tr').length === 100")
		page.click("a", "Next page")
		page.until("the last page of "+view, "document.querySelector('tbody tr:last-child th')?.innerText.trim() === '"+name(100)+"' && document.querySelector('.paging').innerText.trim() === 'First page'")
		page.click("a", "First page")
		page.until("the first page of "+view, "document.querySelectorAll('tbody tr').length === 100 && document.querySelector('.paging').innerText.trim() === 'Next page'")
	}
}

func (w *consoleWorld) audit() {
	const queue = "browser-audit"
	id := w.create(queue)
	page := w.open(w.admin(), "queues?name="+queue)
	page.click("button", "Pause …")
	page.write("INC-7 <b>bold</b>")
	page.press("Enter")
	page.shows("Paused " + queue + ".")
	refused := w.call(http.MethodPost, pathAdmin+"/tasks/"+id+"/requeue", w.admin(), nil)
	w.expect(refused, http.StatusConflict, "task_not_in_dlq", "requeue a task that has not failed")

	// Who did it, and what the log has more about.
	page.click("a", "What administrators did")
	page.shows("Reason: INC-7 <b>bold</b>")
	page.click("a", "queue.pause")
	page.shows("Who did it")
	page.shows("INC-7 <b>bold</b>")
	var request string
	page.eval("document.querySelector('[aria-label=\"Copy the request ID\"]').dataset.text", &request)
	records := w.call(http.MethodGet, pathAudit+"?action=queue.pause&target="+queue, w.admin(), nil)
	if !strings.Contains(records.raw, fmt.Sprintf(`"requestId":%q`, request)) {
		w.t.Errorf("the page has the request ID %q, and the trail says %s", request, records.raw)
	}

	// The filter goes into the address, and what the server refused is there too.
	page.click("nav a", "Audit")
	rows := func(n int) string { return fmt.Sprintf("document.querySelectorAll('tbody tr').length === %d", n) }
	page.fill("Target", id)
	page.press("Enter")
	page.until("the one record of the task", rows(1))
	page.shows("Refused")
	page.shows("Code: task_not_in_dlq")
	page.until("the filter in the address", "new URLSearchParams(location.search).get('target') === "+fmt.Sprintf("%q", id))
	page.eval("document.querySelector('input[type=datetime-local]').value = '2100-01-01T00:00'", nil)
	page.click("button", "Filter")
	page.shows("No record fits.")
	page.until("the time in the address", "new URLSearchParams(location.search).get('since') === new Date(2100, 0, 1).toISOString()")
	page.open(w.base + "/console/audit?id=no-such-record&at=2026-12-28T00:00:00Z")
	page.shows("There is no such record.")

	// An operator reads what the administrators of every tenant did.
	other := w.call(http.MethodPost, pathAdminQueues+"/"+queue+"/pause", w.adminToken(isoTenantB), nil)
	w.expect(other, http.StatusOK, "", "pause the queue of another tenant")
	operator := w.open(w.scopedToken(consoleTenant, []string{auth.ScopeOperator}, nil), "audit?target="+queue)
	operator.until("the records of both tenants", rows(2))
	operator.shows(isoTenantB)
	if views := navigation(operator); views != "Tasks, Audit, Cluster" {
		w.t.Errorf("the navigation offers an operator %q", views)
	}
	var links string
	operator.eval("[...document.querySelectorAll('td a')].map((a) => a.href).join(', ')", &links)
	if links != "" {
		w.t.Errorf("the targets lead to %s, which an operator may not see", links)
	}
	operator.click("a", "queue.pause")
	operator.shows("Who did it")
}

func (w *consoleWorld) cluster() {
	operator := w.scopedToken(consoleTenant, []string{auth.ScopeOperator}, nil)
	page := w.open(operator, "cluster")
	page.shows("This node runs without raft.enabled and has no other members.")
	page.shows("This server")
	page.shows("Cluster version")

	member := func(id string, more string) string {
		return fmt.Sprintf(`{"id":%q,"raftAddr":"%s:7000","httpAddr":"http://%s:8080"%s}`, id, id, id, more)
	}
	const (
		leads  = `,"suffrage":"voter","leader":true,"lastContactMs":0,"appliedIndex":4711`
		votes  = `,"suffrage":"voter","leader":false,"lastContactMs":20,"appliedIndex":4709`
		joins  = `,"suffrage":"non-voter","leader":false,"lastContactMs":20,"appliedIndex":17`
		silent = `,"suffrage":"voter","leader":false,"lastContactMs":61000,"problem":"http://it has not answered: connection refused"`
		lost   = `,"suffrage":"voter","leader":false,"problem":"http://it has not answered: connection refused"`
		alone  = `,"suffrage":"voter","leader":false,"appliedIndex":4709`
	)
	group := func(number int, leader string, members ...string) string {
		return fmt.Sprintf(`{"group":%d,"leader":%q,"members":[%s]}`, number, leader, strings.Join(members, ","))
	}
	for name, tc := range map[string]struct {
		groups, more string
		says         []string
	}{
		"healthy": {
			groups: group(0, "n-1", member("n-1", leads), member("n-2", votes), member("n-3", votes)),
			says:   []string{"Healthy", "All 3 nodes answer, and n-1 leads every shard. The cluster goes on when one of them is lost.", "1 of 1 shard", "4,709"},
		},
		"two nodes": {
			groups: group(0, "n-1", member("n-1", leads), member("n-2", votes)),
			says:   []string{"Healthy", "The cluster stops when one of them is lost."},
		},
		"a node that is down": {
			groups: group(0, "n-1", member("n-1", leads), member("n-2", votes), member("n-3", silent)),
			says:   []string{"A node is away", "n-3 does not answer. The cluster stops when one more is lost.", "Needs every node", "61 s ago", "http://it has not answered: connection refused"},
		},
		"no quorum": {
			groups: group(0, "", member("n-1", alone), member("n-2", lost), member("n-3", lost)) + "," + group(1, "", member("n-1", alone), member("n-2", lost), member("n-3", lost)),
			says:   []string{"No leader", "No shard has a leader. Nobody can write to them", "n-2 and n-3 do not answer. Those that are left are no majority"},
		},
		"a shard without a leader": {
			groups: group(0, "n-1", member("n-1", leads), member("n-2", votes), member("n-3", votes)) + "," + group(1, "", member("n-1", alone), member("n-2", alone), member("n-3", alone)),
			says:   []string{"No leader", "Shard 1 has no leader. Nobody can write to it"},
		},
		"leaders on two nodes": {
			groups: group(0, "n-1", member("n-1", leads), member("n-2", votes)) + "," + group(1, "n-2", member("n-1", votes), member("n-2", leads)),
			says:   []string{"2 nodes lead", "n-1 and n-2 lead 2 shards between them"},
		},
		"a node that joins": {
			groups: group(0, "n-1", member("n-1", leads), member("n-2", joins)),
			says:   []string{"Changes its members", "n-2 has no vote", "Non-voter", "4,694"},
		},
		"a change that was interrupted": {
			groups: group(0, "n-1", member("n-1", leads)), more: `,"leftover":[` + member("n-9", "") + `]`,
			says: []string{"A change is not finished", "The cluster knows n-9, but no shard does"},
		},
		"nodes that were given up": {
			groups: group(0, "", member("n-1", alone), member("n-2", lost)), more: `,"recovery":{"restart":"n-1","lost":["n-2"],"stay":["n-1"]}`,
			says: []string{"n-1 leaves n-2 behind when it starts the next time"},
		},
		"nodes that have to follow": {
			groups: group(0, "", member("n-1", alone), member("n-2", alone)), more: `,"awaited":["n-2"]`,
			says: []string{"Waits for others", "once n-2 do so too"},
		},
	} {
		w.instead(http.MethodGet, "/admin/cluster/members", func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(rw, `{"clusterId":"c-1","groups":[%s]%s}`, tc.groups, tc.more)
		})
		page.click("button", "Refresh")
		for _, text := range tc.says {
			page.until(name+" to say "+text, fmt.Sprintf("document.body.innerText.includes(%q)", text))
		}
	}
}
