//go:build browser

package console

import (
	"fmt"
	"net/http"
	"strings"
)

// subscriptions administers the subscriptions of a topic, whose messages come through
// the API.
func (w *consoleWorld) subscriptions() {
	const topic, path = "browser-orders", "/v1/codeq/admin/topics/browser-orders"
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 3}
	w.Expect(w.Call(http.MethodPut, path, w.admin(), policy), http.StatusCreated, "", "create the topic")
	publish := func(id, region string) {
		w.T.Helper()
		w.Expect(w.Call(http.MethodPost, "/v1/codeq/topics/"+topic+"/publish", w.ProducerToken(consoleTenant), map[string]any{
			"messageId": id, "payload": map[string]any{"total": 12}, "metadata": map[string]string{"region": region},
		}), http.StatusAccepted, "", "publish "+id)
	}
	stored := func(name string) string {
		return w.Call(http.MethodGet, path+"/subscriptions/"+name, w.admin(), nil).Raw
	}

	page := w.open(w.admin(), "topics?name="+topic)
	page.click("button", "Add a subscription …")
	page.fill("Name", "Billing")
	page.click("dialog button", "Go on")
	page.shows("Policy of browser-orders:billing")
	page.fill("Metadata that a message must have", `{"codeq.region": "eu"}`)
	page.click("button", "Save")
	page.until("the error at its field", "document.querySelector('.field:has(> [aria-invalid]) .error') && document.activeElement.localName === 'textarea'")
	page.fill("Metadata that a message must have", `{"region": "eu"}`)
	page.fill("Attempts", "7")
	page.click("button", "Save")
	page.shows("Saved the subscription browser-orders:billing.")
	page.shows("It gets the messages whose metadata has all of this.")
	if saved := stored("billing"); !strings.Contains(saved, `"filter":{"metadata":{"region":"eu"}}`) || !strings.Contains(saved, `"maxAttempts":7`) {
		w.T.Errorf("saved %s", saved)
	}

	w.Expect(w.Call(http.MethodPut, path+"/subscriptions/search", w.admin(), policy), http.StatusCreated, "", "subscribe search")
	publish("browser-1", "eu")
	publish("browser-2", "us")
	page.open(w.Base + "/console/topics?name=" + topic)
	page.shows("Each subscription has a policy of its own.")
	// The word for a queue that no worker takes from is another one after ten seconds.
	row := func(name, rest string) string {
		return fmt.Sprintf(`/^%s (Just arrived|No worker) %s$/.test(document.querySelector('[data-key="%s:%s"]')?.innerText.split(/\s+/).join(' '))`, name, rest, topic, name)
	}
	both := row("billing", "1 0 0 0 region=eu") + " && " + row("search", "2 0 0 0 all of them")
	page.until("how both queues are doing", both)

	// The API has them in pages, and the topic shows the ones of every page.
	onePerPage := func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/topics/"+topic+"/subscriptions") {
			query := r.URL.Query()
			query.Set("limit", "1")
			r.URL.RawQuery = query.Encode()
		}
		return false
	}
	w.meddle(onePerPage)
	w.T.Cleanup(w.asUsual)
	page.open(w.Base + "/console/topics?name=" + topic)
	page.until("the subscriptions of both pages", "document.querySelectorAll('tbody tr').length === 2")
	w.asUsual()

	// Whoever may read the queues sees the same, and can change nothing.
	reader := w.open(w.ScopedToken(consoleTenant, []string{"codeq:queues:read"}, nil), "topics?name="+topic)
	reader.until("how both queues are doing for a reader", both)
	for _, more := range []string{"", "&subscription=billing", "&subscription=billing&edit=1", "&subscription=none"} {
		reader.open(w.Base + "/console/topics?name=" + topic + more)
		reader.until("what topics?name="+topic+more+" shows", "document.querySelector('.updated')?.textContent.startsWith('Updated')")
		if found := buttons(reader); found != "" {
			w.T.Errorf("topics?name=%s%s has the buttons %s for a token that only reads", topic, more, found)
		}
	}

	// The queue, the task and the subscription lead to each other.
	page.click("a", "search")
	page.shows("It gets every message of the topic.")
	page.click(".facts a", topic+":search")
	page.shows("Next to be claimed")
	page.click(".facts a", "browser-1:search")
	page.click(".facts a", "billing")
	page.until("the task of the other subscription", "document.querySelector('h1').innerText.trim() === 'browser-1:billing' && document.body.innerText.includes('billing, search')")
	page.open(w.Base + "/console/queues?name=" + topic + ":search")
	page.click("a", "Subscription of the topic")

	// With its tasks, and only when its name is typed.
	page.click("button", "Delete …")
	page.shows("2 tasks wait in its queue")
	page.fill("Type browser-orders:search to confirm", topic+":search")
	page.click("dialog button", "Delete it with its tasks")
	page.shows("Deleted the subscription browser-orders:search.")
	page.until("the topic with the other one", "document.querySelectorAll('tbody tr').length === 1")
	if gone := w.Call(http.MethodGet, path+"/subscriptions/search", w.admin(), nil); gone.Status != http.StatusNotFound {
		w.T.Errorf("the subscription is still there: %s", gone.Raw)
	}

	// A task that arrives meanwhile keeps the one that had none.
	w.Expect(w.Call(http.MethodPost, "/v1/codeq/admin/queues/"+topic+":billing/purge?state=ready", w.admin(), nil), http.StatusOK, "", "purge billing")
	page.open(w.Base + "/console/topics?name=" + topic + "&subscription=billing")
	page.click("button", "Delete …")
	page.fill("Type browser-orders:billing to confirm", topic+":billing")
	publish("browser-3", "eu")
	page.click("dialog button", "Delete the subscription")
	page.shows("subscription_in_use")
	page.shows("Nothing was changed.")
	page.click("dialog button", "Close")
	page.shows("1 task is ready")
	page.click("button", "Delete …")
	page.shows("1 task waits in its queue")

	page.open(w.Base + "/console/audit?action=subscription.delete&target=" + topic + "%3Asearch")
	page.shows("Deleted: 2")
	page.until("the action in the filter", "document.querySelector('select').value === 'subscription.delete'")
}
