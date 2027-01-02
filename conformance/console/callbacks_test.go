//go:build browser

package console

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// callbacks lets the server give up on a receiver that is down, and sends the callbacks
// again once it is back.
func (w *consoleWorld) callbacks() {
	const command = "browser-callback"
	hook := suite.NewEventReceiver(w.T, http.StatusServiceUnavailable)
	ids := make([]string, 3)
	for i := range ids {
		ids[i] = w.create(command, map[string]any{"webhook": hook.URL + "/hook"})
	}
	for range ids {
		id := w.claimNext(command)
		done := map[string]any{"status": "COMPLETED", "result": suite.OkResult}
		w.Expect(w.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", w.WorkerToken(consoleTenant, "worker-1"), done), http.StatusOK, "", "complete")
	}

	page := w.open(w.ScopedToken(consoleTenant, []string{"codeq:dlq:manage"}, nil), "tasks?id="+ids[0])
	if got := navigation(page); got != "Tasks, Callbacks" {
		w.T.Errorf("the navigation has %q", got)
	}
	page.click(".facts a", "Callbacks that have not arrived")
	page.click("button", "Refresh")
	rows := func(n int) string { return fmt.Sprintf("document.querySelectorAll('tbody tr').length === %d", n) }
	page.until("all to be given up", rows(3))
	page.shows("answered 503")

	// The receiver is still down, so the server gives this one up once more.
	first := "[...document.querySelectorAll('tbody tr')].find((row) => row.dataset.key.endsWith('" + ids[0] + "'))"
	again := `button[aria-label="Send the callback of ` + ids[0] + ` again"]`
	page.click(again, "")
	page.until("the row to say so", first+"?.innerText.includes('On its way')")
	hook.Wait(w.T, ids[0], 4)
	// The button of the next row has come under the pointer, and nothing moves there.
	page.move(spot{X: 1, Y: 1})
	page.until("the button to be back", first+`?.querySelector('[aria-label^="Send"]')`)

	hook.Answer(http.StatusNoContent)
	page.click(again, "")
	hook.Wait(w.T, ids[0], 5)
	page.until("the row to be gone", rows(2))
	page.click("button", "Send all of these again …")
	page.shows("Send 2 callbacks again")
	page.click("dialog button", "Send them again")
	page.shows("Sent 2 callbacks again.")
	for _, id := range ids[1:] {
		if last := hook.Wait(w.T, id, 3)[2]; last.Answer != http.StatusNoContent {
			w.T.Errorf("the last callback for %s got %d", id, last.Answer)
		}
	}
	page.shows("No callback was given up.")

	trail := w.open(w.admin(), "audit?action=callback.redeliver")
	trail.until("a record of each", rows(4))
	trail.shows("Task: " + ids[0])

	// The next attempt of one that is on its way comes too soon to be looked at.
	w.instead(http.MethodGet, "/admin/callbacks", func(rw http.ResponseWriter, r *http.Request) {
		if state := r.URL.Query().Get("state"); state != "pending" {
			w.T.Errorf("the page asks for the state %q", state)
		}
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(rw, someCallbacks("pending"))
	})
	page.click("nav a", "On their way")
	page.shows("connection refused")
	page.shows("in 12 min")
}

// someCallbacks is a page of callbacks in one state, as the server lists them after an
// evening on which two receivers were down.
func someCallbacks(state string) string {
	type one struct {
		ID            string     `json:"id"`
		Type          string     `json:"type"`
		State         string     `json:"state"`
		TaskID        string     `json:"taskId"`
		Command       string     `json:"command"`
		Webhook       string     `json:"webhook"`
		OccurredAt    time.Time  `json:"occurredAt"`
		Attempts      int        `json:"attempts"`
		LastAttemptAt time.Time  `json:"lastAttemptAt"`
		LastError     string     `json:"lastError"`
		NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	}
	receivers := []struct{ command, webhook, problem string }{
		{"send_email", "https://mail-events.shop.example/hooks/codeq", "answered 503"},
		{"charge-card", "https://billing.shop.example/callbacks/charges?source=codeq", "connection refused"},
		{"import-orders", "https://partner.example/v2/orders/imports/finished", "the certificate was not accepted: x509: certificate signed by unknown authority"},
	}
	types := []string{"task.completed", "task.completed", "task.dead_lettered", "task.failed", "task.cancelled", "task.expired"}
	now := time.Now()
	list := make([]one, 0, 9)
	for i := range 9 {
		to := receivers[i%3]
		task := fmt.Sprintf("%08x-9be8-4610-ae6e-56203496b%03x", 0x27a77b97+i*0x1234567, 0x212+i)
		last := now.Add(-time.Duration(7+11*i) * time.Minute)
		c := one{
			ID: "evt-9f2c51d07a3be846-" + task, Type: types[i%len(types)], State: state, TaskID: task, Command: to.command, Webhook: to.webhook,
			OccurredAt: last.Add(-24 * time.Hour), Attempts: 74 - i, LastAttemptAt: last, LastError: to.problem,
		}
		if state == "pending" {
			next := now.Add(time.Duration(12+i)*time.Minute + 30*time.Second)
			c.NextAttemptAt = &next
		}
		list = append(list, c)
	}
	encoded, _ := json.Marshal(map[string]any{"callbacks": list, "nextCursor": "next"})
	return string(encoded)
}
