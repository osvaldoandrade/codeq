package differential

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
)

// queue names a queue for an administrator.
func (g *generator) queue() string {
	if g.chance(4) {
		return one(g, "a%20b", "-x", "{{repeat:201:c}}", "%2F", "nowhere")
	}
	return one(g, g.command(), g.command(), g.command(), shaky)
}

func (g *generator) queueStats() {
	g.get(one(g, admin, reader, stranger), "/admin/queues/"+g.queue())
}

func (g *generator) listQueues() {
	n := g.get(one(g, admin, admin, reader, stranger, cleaner), "/admin/queues"+one(g, "", "?limit=1", "?limit=2", "?limit=0", "?limit=500", "?limit=x", "?cursor=x", "?allTenants=true", "?allTenants=maybe", "?other=1"))
	g.more(admin, "/admin/queues?limit=1", n)
}

// more goes on with a page, sometimes with the cursor of another listing.
func (g *generator) more(as, path string, n int) {
	if g.chance(50) {
		if g.chance(10) {
			n = g.before()
		}
		g.get(as, fmt.Sprintf("%s&cursor={{cursor:%d}}", path, n))
	}
}

func (g *generator) listTasks() {
	queue := g.queue()
	state := one(g, "ready", "ready", delayed, delayed, "inProgress", dead, dead, "completed", "completed", "failed", "cancelled", "lost", "")
	if queue == grave {
		state = one(g, "ready", delayed) // the others are in the order of the IDs
	} else if g.chance(25) {
		queue = g.fill(state)
	}
	path := "/admin/queues/" + queue + "/tasks?state=" + state
	filter := ""
	if g.chance(20) {
		filter = one(g, "&metadata.region=eu", "&metadata.region=eu&metadata.kind=a", "&metadata.region=", "&metadata.=x", "&metadata.region=eu&metadata.region=us", "&region=eu", "&metadata.%zz=1")
	}
	as := one(g, admin, admin, admin, reader, stranger)
	n := g.get(as, path+filter+one(g, "", "&limit=1", "&limit=2", "&limit=2", "&limit=500", "&limit=501", "&limit=0", "&limit=-1", "&limit=1&limit=2"))
	g.more(as, path+filter+"&limit=2", n)
}

func (g *generator) change(queue, what string) {
	f := fields{}
	g.some(&f, 60, "reason", `"down & out <1>"`, `"{{repeat:500:r}}"`, `""`, `"back"`, beyond, `"{{repeat:501:r}}"`, `"{{repeat:500:é}}"`)
	if g.chance(30) {
		f = nil
	}
	g.call(one(g, admin, admin, admin, reader, stranger), http.MethodPost, "/admin/queues/"+queue+"/"+what, f)
}

// pause often finds the queue paused already, which keeps the first pause as it is.
func (g *generator) pause() {
	queue := g.queue()
	g.change(queue, "pause")
	if g.chance(35) {
		g.change(queue, "pause")
	}
}

func (g *generator) resume() { g.change(g.queue(), "resume") }

func (g *generator) purge() {
	queue, state := g.queue(), one(g, "ready", "ready", delayed, delayed, dead, dead, "inProgress", "")
	if g.chance(60) {
		queue = g.fill(state)
	}
	limit := one(g, "", "&limit=1", "&limit=2", "&limit=1000", "&limit=1001", "&limit=0", "&limit=x")
	if queue == grave {
		limit = "" // which of the copies go would depend on their IDs
	}
	g.call(one(g, admin, admin, admin, cleaner, stranger), http.MethodPost, "/admin/queues/"+queue+"/purge?state="+state+limit, nil)
}

func (g *generator) requeueAll() {
	queue := g.queue()
	if g.chance(50) {
		queue = g.bury()
	}
	if queue == grave {
		queue = "render" // the copies would get their sequences in the order of their IDs
	}
	g.call(one(g, admin, admin, cleaner, reader), http.MethodPost, "/admin/queues/"+queue+"/dlq/requeue"+one(g, "", "", "?limit=1", "?limit=1000", "?limit=1001", "?limit=0"), nil)
}

// policy is that of a topic or of a subscription.
func (g *generator) policy(topic string) fields {
	f := fields{}
	ordered := g.chance(25)
	if ordered {
		f = append(f, field{tiers, g.value("[0]", "[0]", "[0]", "[3]", beyond, "[0,3]")}, field{"ordered", yes})
	} else {
		g.some(&f, 97, tiers, "[0,1,2,3,4,5,6,7,8,9]", "[0,1,2,3,4,5,6,7,8,9]", "[5,0,3]", "[0,3,5,9]", "[0]", beyond, "[]", "[10]", "[0,0]", "[-1]", null)
	}
	g.some(&f, 97, attempts, "1", "2", "2", "3", "3", "100", beyond, "0", "101")
	g.some(&f, 35, "retry", g.retry(topic))
	g.some(&f, 45, "deadLetterTopicRef", `"grave"`, `"grave"`, `"grave"`, `"grave"`, `"render"`, `"orders"`, `"nowhere"`, beyond, `""`, `"Not A Label"`)
	g.some(&f, 20, "retentionSeconds", "600", "86400", "2147483647", beyond, "0", "-1", "2147483648")
	g.some(&f, 15, "dlqRetentionSeconds", "600", "86400", beyond, "0", "-1")
	g.some(&f, 15, "maxConsumers", "1", "2", "2", "10000", beyond, "0", "10001", "-1")
	// The slowest rate there is gives back less than a tenth of a task while the servers live.
	// The fastest one gives back a task in ten microseconds. Where a claim looks more than
	// once, as into each shard, it depends on the time between two looks what it gets.
	fast := "100000"
	if g.profile.named() {
		fast = "0.001"
	}
	g.some(&f, 12, "maxDispatchPerSecond", "0.001", "0.001", fast, beyond, "0", "0.0001", "100001", "-1")
	if g.wild || slices.ContainsFunc(f, func(one field) bool { return one.name == "maxDispatchPerSecond" }) {
		g.some(&f, 50, "dispatchBurst", "1", "2", "3", beyond, "0", "100001")
	}
	g.some(&f, 15, "maxInFlightPerKey", "1", "2", "3", beyond, "0", "10001")
	if topic == vault && g.profile.durable {
		g.some(&f, 85, "absoluteExpiry", yes)
		g.some(&f, 80, "retentionSeconds", "86400", "7200")
		g.some(&f, 10, "visibilityFloor", `"{{now-60}}"`, `"{{nano-60}}"`, beyond, `"{{now+60}}"`)
	} else if g.wild {
		g.some(&f, 10, "absoluteExpiry", yes, "false")
	}
	return f
}

// retry has delays that are longer than a pair of servers lives.
func (g *generator) retry(topic string) string {
	policies := []string{"fixed", "linear", "exponential", beyond, "sometimes", ""}
	if topic == shaky {
		policies = []string{"exp_full_jitter", "exp_equal_jitter"}
	}
	f := fields{{"policy", quoted(g.value(policies...))}}
	g.some(&f, 97, "baseSeconds", "100", "100", "300", beyond, "0", "2592001")
	g.some(&f, 97, "maxSeconds", "900", "900", "2592000", beyond, "250", "2592001")
	if g.wild {
		g.some(&f, 5, "factor", "2")
	}
	return f.String()
}

func (g *generator) topic() string {
	if g.wild && g.chance(15) {
		return one(g, "Orders", "-x", "a_b", "{{repeat:63:t}}", "{{repeat:64:t}}", "a%20b", "orders:audit", tenantA+".orders")
	}
	return one(g, "render", "render", "orders", "orders", "orders", "mail", grave, grave, vault, vault, shaky)
}

func (g *generator) putTopic() {
	topic := g.topic()
	g.call(one(g, admin, admin, admin, admin, admin, admin, stranger, reader), http.MethodPut, "/admin/topics/"+topic, g.policy(topic))
}

func (g *generator) readTopics() {
	if g.chance(50) {
		g.get(one(g, admin, reader, stranger, producer), "/admin/topics/"+g.topic())
		return
	}
	n := g.get(one(g, admin, reader, stranger), "/admin/topics"+one(g, "", "?limit=1", "?limit=2", "?limit=501", "?limit=", "?sort=1", "?cursor=%21"))
	g.more(admin, "/admin/topics?limit=1", n)
}

func (g *generator) deleteTopic() {
	g.call(one(g, admin, admin, admin, stranger, reader), http.MethodDelete, "/admin/topics/"+g.topic()+one(g, "?deletionPolicy=Delete", "?deletionPolicy=Delete", "?deletionPolicy=Delete", "", "?deletionPolicy=delete"), nil)
}

func (g *generator) subscription() string {
	return g.value("audit", "audit", "audit", "billing", "billing", "stock", beyond, one(g, "Audit", "-x", "{{repeat:64:s}}", "a:b"))
}

func (g *generator) putSubscription() {
	f := g.policy("orders")
	g.some(&f, 50, "filter", `{"metadata":{"region":"eu"}}`, `{"metadata":{"region":"eu"}}`, `{"metadata":{"region":"us","kind":"a"}}`, null, beyond, `{"metadata":{}}`, `{}`, `{"metadata":{"codeq.x":"1"}}`, `{"other":1}`)
	g.call(one(g, admin, admin, admin, admin, stranger, reader), http.MethodPut, "/admin/topics/"+one(g, "orders", "orders", "orders", "orders", "orders", "orders", "mail", vault)+"/subscriptions/"+g.subscription(), f)
}

// ordersWithSubscriptions is a topic that messages can be published to.
func (g *generator) ordersWithSubscriptions() {
	g.orders = true
	g.call(admin, http.MethodPut, "/admin/topics/orders", fields{{tiers, "[0,1,2,3,4,5,6,7,8,9]"}, {attempts, "2"}})
	for _, name := range []string{"audit", "billing"} {
		f := fields{{tiers, "[0]"}, {attempts, one(g, "1", "2")}}
		g.some(&f, 40, "filter", `{"metadata":{"region":"eu"}}`)
		g.some(&f, 40, "ordered", yes)
		g.some(&f, 40, "deadLetterTopicRef", `"grave"`)
		g.call(admin, http.MethodPut, "/admin/topics/orders/subscriptions/"+name, f)
	}
}

func (g *generator) readSubscriptions() {
	if g.chance(50) {
		g.get(one(g, admin, reader, stranger), "/admin/topics/orders/subscriptions/"+g.subscription())
		return
	}
	n := g.get(one(g, admin, reader, stranger), "/admin/topics/"+one(g, "orders", "orders", "mail", "nowhere")+"/subscriptions"+one(g, "", "?limit=1", "?limit=501", "?x=1"))
	g.more(admin, "/admin/topics/orders/subscriptions?limit=1", n)
}

func (g *generator) deleteSubscription() {
	g.call(one(g, admin, admin, admin, stranger, reader), http.MethodDelete, "/admin/topics/orders/subscriptions/"+g.subscription()+
		one(g, "?deletionPolicy=Delete", "?deletionPolicy=Delete", "?deletionPolicy=Delete&purge=true", "?deletionPolicy=Delete&purge=true", "", "?deletionPolicy=Delete&purge=maybe"), nil)
}

func (g *generator) publish() {
	if !g.orders && g.chance(80) {
		g.ordersWithSubscriptions()
	}
	f := fields{}
	g.some(&f, 97, payloadField, g.payload())
	g.some(&f, 70, "messageId", `"{{run}}.msg-1"`, `"{{run}}.msg-2"`, `"{{run}}.msg-3"`, `"{{run}}.msg-4"`, beyond, `"a b"`, `"{{repeat:137:m}}"`, `""`)
	g.some(&f, 40, "metadata", metadata...)
	g.some(&f, 30, "priority", "0", "3", "5", "9", beyond, "10", "-1")
	g.timing(&f)
	g.some(&f, 15, attempts, "1", "2", "0", beyond, "-1")
	g.some(&f, 8, "maxDeferrals", "1", "0", beyond, "-1")
	g.some(&f, 20, concurrencyField, `"c1"`, `"c1"`, `"c2"`, beyond, `"a b"`)
	if g.wild {
		g.some(&f, 15, "concurrencyLimit", "1", "2", "10001")
	}
	g.some(&f, 10, "webhook", hooks...)
	g.trace(&f)
	if g.wild {
		g.some(&f, 12, one(g, commandField, taskIDField, idempotencyField, deduplicationField, "expiresAt"), `"x"`)
	}
	f = g.withName("messageId", f)
	g.filled = append(g.filled, "orders:audit", "orders:billing")
	n := g.call(one(g, producer, producer, producer, admin, stranger), http.MethodPost, "/topics/"+one(g, "orders", "orders", "orders", "orders", "orders", "orders", "orders", "orders", "orders", "mail", "mail", one(g, "nowhere", "Orders", vault))+"/publish", f)
	if g.chance(15) {
		g.add(g.ops[n-1])
	}
}

func (g *generator) schedule() string {
	return g.value("nightly", "nightly", "nightly", "weekly", "other", beyond, one(g, "Nightly", "-x", "{{repeat:64:s}}", "a.b"))
}

// rules are cron rules. None of them has a slot while the servers live: they name a month
// that is half a year away.
var rules = []string{
	"0 3 1 {{month+6}} *", "0 3 1 {{month+6}} *", "*/15 1-5/2 1,15 {{month+6}} *", "30 4 * {{month+6}} 1-5", "0 0 29 {{month+6}} 7", "@every 720h", "@every 720h1m30s",
	beyond, "0 0 31 2 *", "* * * * * *", "nonsense", "", "@reboot", "61 * * * *", "0 3 1 JAN *", "TZ=UTC 0 3 1 {{month+6}} *", "5-1 * * * *",
}

func (g *generator) putSchedule() {
	g.schedules = true
	f := fields{}
	g.some(&f, 98, "cron", quoted(g.value(rules...)))
	g.some(&f, 30, "timezone", `"America/Sao_Paulo"`, `"Europe/Berlin"`, `"UTC"`, `""`, beyond, `"Mars/Base"`, `"Local"`)
	g.some(&f, 98, commandField, `"render"`, `"orders"`, `"mail"`, quoted(g.command()), beyond, quoted(g.strangeCommand()))
	g.some(&f, 70, "payload", append([]string{null}, payloads...)...)
	g.some(&f, 30, "priority", "0", "3", "5", beyond, "10", "-1")
	g.some(&f, 20, attempts, "1", "2", "0", beyond, "101")
	g.some(&f, 10, "webhook", hooks...)
	g.some(&f, 25, "paused", yes, yes, "false")
	g.some(&f, 15, "jitterSeconds", "0", "60", "3600", beyond, "3601", "-1")
	g.some(&f, 25, "catchUp", `{"policy":"all","max":24}`, `{"policy":"all"}`, `{"policy":"none"}`, beyond, `{"policy":"one","max":1}`, `{"policy":"all","max":101}`, `{}`, `{"policy":"one","x":1}`)
	g.some(&f, 25, "overlap", `"skip"`, `"allow"`, beyond, `""`, `"queue"`)
	g.call(one(g, admin, admin, admin, cleaner, stranger, reader), http.MethodPut, "/admin/schedules/"+g.schedule(), f)
}

func (g *generator) readSchedules() {
	if g.chance(50) {
		g.get(one(g, admin, cleaner, stranger, reader), "/admin/schedules/"+g.schedule())
		return
	}
	n := g.get(one(g, admin, cleaner, stranger), "/admin/schedules"+one(g, "", "?limit=1", "?limit=2", "?limit=0", "?limit=501", "?x=1", "?cursor=x"))
	g.more(admin, "/admin/schedules?limit="+strconv.Itoa(1+g.rng.IntN(2)), n)
}

func (g *generator) deleteSchedule() {
	g.call(one(g, admin, admin, stranger, reader), http.MethodDelete, "/admin/schedules/"+g.schedule(), nil)
}

func (g *generator) runSchedule() {
	if !g.schedules && g.chance(80) {
		g.putSchedule()
	}
	g.call(one(g, admin, admin, cleaner, stranger, reader), http.MethodPost, "/admin/schedules/"+one(g, "nightly", "nightly", g.schedule())+"/run", nil)
}
