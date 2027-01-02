package differential

import (
	"fmt"
	"net/http"
	"strconv"
)

// The queues. grave is the dead-letter topic of the others. Its tasks are copies with an ID
// that is a hash of times, so two servers sort them in different ways, and the generator
// asks for nothing that depends on the order of their IDs. shaky has the retries with
// jitter, and nobody gives one of its tasks back.
const (
	grave = "grave"
	crypt = "crypt" // the dead-letter topic of grave
	shaky = "shaky"
	twice = "twice" // has only tasks that come back, see reuse and endTwice
	vault = "vault" // the topic whose tasks have a deadline
)

func (g *generator) command() string {
	return one(g, "render", "render", "render", "render", "Render", "orders", "orders", "orders", "orders", "mail", "mail",
		grave, vault, vault, "orders:audit", "orders:billing", tenantA+".orders")
}

// strangeCommand is for a place where any text can stand.
func (g *generator) strangeCommand() string {
	return one(g, "", " ", "-render", "a/b", "a b", "ä", "{{repeat:200:c}}", "{{repeat:201:c}}", "{{repeat:136:c}}", "{{repeat:137:c}}",
		tenantB+".orders", "RENDER", "1", "orders:", ":audit", "system:x", "codeq.x", "a@b+c:d.e_f-g")
}

var payloads = []string{
	plain, plain, plain, `{"b":{"z":1,"a":[1,2.50,1e2]},"a":null}`, `"<b>&\u2028 é 😀"`, `12345678901234567890`, `{"id":9007199254740993,"f":0.1,"e":1E5}`,
	`[]`, `{}`, `""`, `true`, `-0`, `1.0`, `"\u0000\u001f\u007f\"\\\/"`, `{"a":1,"a":2}`, `{"":{"":""}}`, `"{{now+0}}"`, "{ \"spaced\" : [ 1 , 2 ] }", `"\ud800"`,
}

func (g *generator) payload() string { return one(g, payloads...) }

func (g *generator) taskID() string { return fmt.Sprintf("{{run}}.job-%d", g.rng.IntN(6)) }

// createFields is a create, or an item of a batch of them.
func (g *generator) createFields() fields {
	command := g.command()
	if g.wild && g.chance(12) {
		command = g.strangeCommand()
	}
	return g.createFieldsFor(command)
}

func (g *generator) createFieldsFor(command string) fields {
	g.filled = append(g.filled, command)
	f := fields{{commandField, quoted(command)}}
	g.some(&f, 99, payloadField, g.payload(), beyond, null)
	g.some(&f, 50, "priority", "0", "0", "3", "5", "9", "5", "1", beyond, "-1", "10")
	g.timing(&f)
	g.some(&f, 25, attempts, "1", "1", "2", "3", "0", "100", beyond, "-1", "101")
	g.some(&f, 12, "maxDeferrals", "1", "2", "0", beyond, "-1")
	g.identify(&f)
	g.some(&f, 12, "webhook", hooks...)
	g.some(&f, 35, "metadata", metadata...)
	g.trace(&f)
	if command == vault && g.profile.durable {
		g.some(&f, 85, "expiresAt", `"{{now+3600}}"`, `"{{now+3600}}"`, `"{{nano+3000}}"`, `"{{zone+3600}}"`, beyond, `"{{now+9000000}}"`, `"{{now-5}}"`, `"soon"`)
	} else if g.wild {
		g.some(&f, 8, "expiresAt", `"{{now+3600}}"`)
	}
	return g.withName(taskIDField, f)
}

// timing has every delay longer than a pair of servers lives.
func (g *generator) timing(f *fields) {
	g.some(f, 15, "delaySeconds", around(g.profile.delaySeconds, "0", "600", "600", "3600", beyond, "-1")...)
	g.some(f, 8, "runAt", `"{{now+3600}}"`, `"{{nano+600}}"`, `"{{zone+3600}}"`, `"{{now-60}}"`, beyond, `"tomorrow"`, `""`, `"{{now+9000000}}"`)
}

// identify gives a create the names that make it the same as another one.
func (g *generator) identify(f *fields) {
	switch g.rng.IntN(10) {
	case 0, 1, 2:
		*f = append(*f, field{taskIDField, quoted(g.taskID())})
	case 3, 4:
		*f = append(*f, field{idempotencyField, g.value(`"k1"`, `"k2"`, `"k1"`, `"k/3 ü"`, beyond, `"a\u0000b"`, `""`)})
	case 5, 6:
		*f = append(*f, field{deduplicationField, g.value(`"d1"`, `"d2"`, `"d1"`, `"d\u0000<3>"`, beyond, `""`)})
	case 7:
		if g.wild {
			*f = append(*f, field{taskIDField, quoted(one(g, "", "a/b", "-x", "{{run}}.{{repeat:190:i}}", "{{repeat:201:i}}"))},
				field{idempotencyField, one(g, `"k1"`, `""`)})
		}
	}
	if g.chance(25) {
		*f = append(*f, field{concurrencyField, g.value(`"c1"`, `"c1"`, `"c1"`, `"c2"`, `"c2"`, beyond, `"a b"`, `""`)})
		g.some(f, 50, "concurrencyLimit", "1", "2", "2", "10000", beyond, "0", "10001", "-1")
	} else if g.wild {
		g.some(f, 5, "concurrencyLimit", "2")
	}
}

// hooks are webhooks. The servers may call the receiver of the test and no other address.
var hooks = []string{
	`"{{hook}}/ok/{{run}}/1"`, `"{{hook}}/ok/{{run}}/2?a=1&b=<2>"`, `"{{hook}}/ok/{{run}}/3"`, `"{{hook}}/ok/{{run}}/ä b"`,
	beyond, `"http://10.0.0.1/x"`, `"ftp://127.0.0.1/x"`, `"not a url"`, `""`, `"http://elsewhere.test/"`, `"//127.0.0.1/x"`,
}

var metadata = []string{
	`{"region":"eu"}`, `{"region":"eu"}`, `{"region":"us","kind":"a"}`, `{"kind":"a","region":"eu","B.1":"<é>&\u2028"}`, `{}`, `{"k":"{{repeat:256:v}}"}`, `{"{{repeat:64:k}}":"v"}`, null,
	`{"1":"","2":"","3":"","4":"","5":"","6":"","7":"","8":"","9":"","10":"","11":"","12":"","13":"","14":"","15":"","16":""}`,
	beyond, `{"<b>":"1"}`, `{"codeq.x":"1"}`, `{"a b":"1"}`, `{"k":"{{repeat:257:v}}"}`, `{"{{repeat:65:k}}":"v"}`, `{"n":1}`, `{"":"v"}`,
	`{"1":"","2":"","3":"","4":"","5":"","6":"","7":"","8":"","9":"","10":"","11":"","12":"","13":"","14":"","15":"","16":"","17":""}`,
}

func (g *generator) trace(f *fields) {
	g.some(f, 6, "traceParent", `"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"`, `"00-00000000000000000000000000000000-b7ad6b7169203331-01"`, `"nonsense"`, `"00-0AF7651916CD43DD8448EB211C80319C-b7ad6b7169203331-01"`)
	g.some(f, 4, "traceState", `"vendor=1"`, `"a=1,b=2"`, `"=,"`)
}

func (g *generator) create() {
	n := g.call(one(g, producer, producer, producer, admin), http.MethodPost, tasksPath, g.createFields())
	if g.chance(3) {
		g.ops[n-1].Header = map[string]string{"Traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "Tracestate": "x=1"}
	}
	if g.chance(12) { // a client that was not sure sends it again
		again := g.ops[n-1]
		g.add(again)
	}
}

func (g *generator) createBatch() {
	count := min(one(g, 1, 2, 3, 4, 2, 3), g.profile.createBatch)
	if g.wild && g.chance(20) {
		count = one(g, 0, g.profile.createBatch) + g.rng.IntN(2)
	}
	items := make([]string, count)
	for i := range items {
		items[i] = g.createFields().String()
		if g.wild && g.chance(8) { // none of these creates a task
			items[i] = one(g, "null", "{}", "1")
		}
	}
	g.call(producer, http.MethodPost, "/tasks/batch", fields{{tasksField, list(items)}})
}

// anyTask names a task for a producer.
func (g *generator) anyTask() string {
	n := g.rng.IntN(20)
	return one(g, "{{created:"+strconv.Itoa(n)+"}}", "{{created:"+strconv.Itoa(n)+"}}", "{{created:"+strconv.Itoa(n)+"}}", "{{held:"+strconv.Itoa(n)+"}}",
		"{{claimed:"+strconv.Itoa(n)+"}}", g.taskID(), one(g, "nobody-knows", "a%2Fb", "%20", "{{repeat:201:i}}"))
}

func (g *generator) cancel() {
	f := fields{}
	g.some(&f, 60, "reason", `"the user left"`, `"<b>"`, `""`, `"{{repeat:1024:r}}"`, beyond, `"{{repeat:1025:r}}"`, `"{{repeat:513:é}}"`)
	if g.chance(30) {
		f = nil
	}
	g.call(one(g, producer, producer, admin, stranger), http.MethodPost, "/tasks/"+g.anyTask()+"/cancel", f)
}

func (g *generator) readTask() {
	g.get(one(g, producer, worker, admin, stranger, foreign), "/tasks/"+g.anyTask())
}

func (g *generator) readResult() {
	g.get(one(g, producer, worker, admin, stranger), "/tasks/"+g.anyTask()+"/result"+one(g, "", "", "?waitSeconds=0", "?waitSeconds=x", "?waitSeconds=-1"))
}

func (g *generator) requeueOne() {
	if g.chance(60) {
		g.bury()
	}
	id := one(g, "{{failed:"+strconv.Itoa(g.rng.IntN(5))+"}}", "{{failed:0}}", g.anyTask())
	g.call(one(g, admin, admin, cleaner, reader, stranger), http.MethodPost, "/admin/tasks/"+id+"/requeue", nil)
}

func (g *generator) deleteTask() {
	g.call(one(g, admin, admin, cleaner, reader, stranger), http.MethodDelete, "/admin/tasks/"+g.anyTask(), nil)
}

func (g *generator) cleanup() {
	f := fields{}
	g.some(&f, 50, "limit", "1", "1000", beyond, "0", "-1", "100000000")
	g.some(&f, 40, "before", `"{{now-10}}"`, `"{{now+60}}"`, `"{{now+0}}"`, `"2020-01-01T00:00:00Z"`, beyond, `"never"`)
	g.call(one(g, admin, cleaner, reader), http.MethodPost, "/admin/tasks/cleanup", f)
}
