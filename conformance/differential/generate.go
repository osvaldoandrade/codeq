package differential

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
)

// Generate turns a seed into a sequence for servers with the settings of a profile.
//
// The steps use few names, so that they meet: the same task IDs, keys, queues and topics
// come again and again. Which task a worker reports on is left open until the step runs,
// see references.go.
func Generate(seed uint64, profile *Profile) *Sequence {
	// #nosec G404 -- a seed has to give the same sequence every time.
	g := &generator{rng: rand.New(rand.NewPCG(seed, 0)), profile: profile}
	for _, setup := range []struct {
		chance int
		do     func()
	}{{55, g.putTopic}, {55, g.putTopic}, {35, g.putTopic}, {30, g.ordersWithSubscriptions}, {15, g.putSchedule}} {
		if g.chance(setup.chance) {
			setup.do()
		}
	}
	// Short sequences find most things sooner, and long ones reach more.
	length := 10 + g.rng.IntN(50)
	choices := steps
	if profile.shards > 1 {
		choices = append(slices.Clone(steps), overShards...)
	}
	for len(g.ops) < length {
		g.wild = g.chance(25)
		g.pick(choices)(g)
	}
	if profile.streams {
		g.add(Op{Do: StepLeave})
	}
	g.lookBack()
	if g.chance(4) { // it takes as long as a hundred other steps
		g.restart(g.rng.IntN(len(g.ops)))
	}
	return &Sequence{Seed: seed, Profile: profile.Name, Ops: g.ops}
}

// restart puts a restart of the servers behind a step. It has the number 0, because the
// numbers behind it are in the references already.
func (g *generator) restart(at int) {
	g.ops = slices.Insert(g.ops, at, Op{Do: StepRestart})
}

type generator struct {
	rng     *rand.Rand
	profile *Profile
	ops     []Op
	// wild says that the step may have values that a server refuses. In the others there
	// are none, or too few requests would get through for the tasks to go anywhere.
	wild bool
	// filled are the queues that should have got a task.
	filled []string
	// hands counts the claims that no report has used up yet, as far as one can tell
	// before the sequence runs. orders and schedules say that there is the topic and a
	// schedule.
	hands             int
	orders, schedules bool
	// unnamed counts the tasks that got a name from withName.
	unnamed int
}

// choice is something that the generator does this often, compared with the others.
type choice struct {
	weight int
	do     func(g *generator)
}

// steps is what a sequence consists of. Workers come first: without claims there is
// nothing to report on.
var steps = []choice{
	{18, (*generator).create},
	{4, (*generator).createBatch},
	{16, (*generator).claim},
	{5, (*generator).claimBatch},
	{2, (*generator).crowd},
	{2, (*generator).divert},
	{1, (*generator).reuse},
	{1, (*generator).endTwice},
	{2, (*generator).turnPages},
	{3, (*generator).heartbeat},
	{3, (*generator).progress},
	{8, (*generator).nack},
	{3, (*generator).tryLater},
	{4, (*generator).deferTask},
	{2, (*generator).abandon},
	{9, (*generator).result},
	{2, (*generator).resultBatch},
	{5, (*generator).cancel},
	{4, (*generator).readTask},
	{3, (*generator).readResult},
	{3, (*generator).requeueOne},
	{2, (*generator).requeueAll},
	{2, (*generator).deleteTask},
	{1, (*generator).cleanup},
	{3, (*generator).queueStats},
	{2, (*generator).listQueues},
	{7, (*generator).listTasks},
	{2, (*generator).pause},
	{3, (*generator).resume},
	{2, (*generator).purge},
	{5, (*generator).putTopic},
	{2, (*generator).readTopics},
	{1, (*generator).deleteTopic},
	{3, (*generator).putSubscription},
	{2, (*generator).readSubscriptions},
	{1, (*generator).deleteSubscription},
	{6, (*generator).publish},
	{3, (*generator).putSchedule},
	{2, (*generator).readSchedules},
	{1, (*generator).deleteSchedule},
	{2, (*generator).runSchedule},
	{1, (*generator).callbacks},
	{2, (*generator).audit},
	{1, (*generator).identity},
	{3, (*generator).lost},
	{1, (*generator).limits},
}

func (g *generator) pick(choices []choice) func(g *generator) {
	total := 0
	for _, c := range choices {
		total += c.weight
	}
	at := g.rng.IntN(total)
	for _, c := range choices {
		if at -= c.weight; at < 0 {
			return c.do
		}
	}
	return choices[0].do
}

func (g *generator) chance(percent int) bool { return g.rng.IntN(100) < percent }

// one returns one of the values. A value that is there twice comes twice as often.
func one[T any](g *generator, values ...T) T { return values[g.rng.IntN(len(values))] }

func (g *generator) add(op Op) int {
	op.N = len(g.ops) + 1
	g.ops = append(g.ops, op)
	return op.N
}

// before returns the number of a step that comes before the next one.
func (g *generator) before() int { return 1 + g.rng.IntN(max(1, len(g.ops))) }

// get adds a request without a body.
func (g *generator) get(as, path string) int {
	return g.add(Op{As: g.sometimesNot(as), Method: http.MethodGet, Path: base + path})
}

// call adds a request with a body, or without one when it is nil.
func (g *generator) call(as, method, path string, body fields) int {
	op := Op{As: g.sometimesNot(as), Method: method, Path: base + path}
	if body != nil {
		op.Body = body.String()
		if g.wild && g.chance(30) && !g.needsName(path) {
			op.Body = g.odd(body)
		}
	}
	if op.As == worker && g.chance(15) {
		op.Header = map[string]string{"X-Worker-Id": one(g, "pod-7", "pod-7", "pod-8", " ", "ä", "{{repeat:128:w}}", "{{repeat:129:w}}", "worker-2")}
	}
	if g.chance(2) {
		op.Header = map[string]string{"X-Request-Id": one(g, "my-request", "{{repeat:128:r}}", "{{repeat:129:r}}", "a<b>&c")}
	}
	if g.chance(1) {
		op.Header = map[string]string{contentType: one(g, "", "text/plain", "application/json; charset=latin1")}
	}
	return g.add(op)
}

// sometimesNot has a request sent by somebody else now and then.
func (g *generator) sometimesNot(as string) string {
	if !g.chance(6) {
		return as
	}
	return one(g, nobody, liar, late, producer, reader, cleaner, worker, narrow, stranger, stranger, foreign, foreign, admin)
}

// lookBack reads what is there at the end, so that the IDs that no answer has shown yet
// have their twins before the stores are compared.
func (g *generator) lookBack() {
	look := func(as, path string) { g.add(Op{As: as, Method: http.MethodGet, Path: base + path}) }
	for _, as := range []string{admin, stranger} {
		look(as, "/admin/audit?limit=500")
		look(as, "/admin/queues?limit=500")
	}
	look(admin, "/admin/queues/"+grave+"/tasks?state=ready&limit=500")
	look(admin, "/admin/topics?limit=500")
	look(admin, "/admin/schedules")
}

// limits sends a body that is as long as the server takes it, or longer by a byte.
func (g *generator) limits() {
	start, end := `{"command":"render","payload":"`, `"}`
	if g.profile.named() {
		end = `","taskId":"` + g.newName() + end // as long as it will be, see runName
	}
	fill := g.profile.bodyBytes - len(start) - len(end) + one(g, -1, 0, 0, 1)
	g.add(Op{As: producer, Method: http.MethodPost, Path: base + tasksPath, Body: fmt.Sprintf("%s{{repeat:%d:x}}%s", start, fill, end)})
}

// lost asks for what there is not.
func (g *generator) lost() {
	as := one(g, admin, worker, nobody)
	switch g.rng.IntN(5) {
	case 0:
		g.add(Op{As: as, Method: one(g, "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"), Path: base + one(g, tasksPath, "/whoami", "/admin/queues")})
	case 1:
		g.add(Op{As: as, Method: one(g, "GET", "POST"), Path: base + one(g, "/tasks/", "/whoami/", "/admin/queues/render/", "/admin/topics/")})
	case 2:
		g.add(Op{As: as, Method: http.MethodGet, Path: one(g, base, base+"/nowhere", "/v1", "/v2/codeq/tasks", base+"//tasks", base+"/../codeq/whoami")})
	case 3:
		g.add(Op{As: as, Method: http.MethodGet, Path: one(g, "/livez", "/healthz", "/readyz", "/readyz/raft", base+"/raft/status")})
	default:
		g.cluster()
	}
}

// cluster asks a server that is alone to change its cluster.
func (g *generator) cluster() {
	as := one(g, operator, operator, operator, admin, worker)
	switch g.rng.IntN(4) {
	case 0:
		g.add(Op{As: as, Method: http.MethodGet, Path: base + "/admin/cluster/members"})
	case 1:
		g.add(Op{As: as, Method: http.MethodPost, Path: base + "/admin/cluster/members", Body: one(g, `{"nodeId":2,"address":"127.0.0.1:1"}`, "{}", "")})
	case 2:
		g.add(Op{As: as, Method: http.MethodDelete, Path: base + "/admin/cluster/members/" + one(g, "1", "2", "x")})
	default:
		g.add(Op{As: as, Method: http.MethodPost, Path: base + "/admin/cluster/transfer", Body: one(g, `{"to":2}`, "{}", "")})
	}
}

func (g *generator) identity() {
	g.add(Op{As: one(g, admin, stranger, producer, reader, worker, second, narrow, foreign, nobody, liar, late), Method: http.MethodGet, Path: base + "/whoami"})
}

func (g *generator) audit() {
	action := one(g, "topic.upsert", "queue.pause", "task.cancel", "dlq.requeue", "schedule.run", "queue.purge", "task.delete", "nonsense")
	query := one(g, "", "?limit=3", "?limit=1", "?action="+action, "?action="+action+"&limit=2", "?actor=ops@a.test", "?actor=app",
		"?target=RENDER", "?target=orders&limit=2", fmt.Sprintf("?since={{after:%d}}", g.before()), fmt.Sprintf("?until={{after:%d}}", g.before()),
		"?limit=0", "?limit=500", "?limit=501", "?limit=x", "?limit=1&limit=2", "?sort=up", "?since=yesterday", "?cursor=nonsense", "?until=2026-01-01")
	n := g.get(one(g, admin, admin, reader, stranger), "/admin/audit"+query)
	if g.chance(40) {
		g.get(admin, fmt.Sprintf("/admin/audit?limit=2&cursor={{cursor:%d}}", n))
	}
}

func (g *generator) callbacks() {
	g.add(Op{Do: StepDeliver})
	g.get(one(g, admin, cleaner, reader), "/admin/callbacks"+one(g, "?state=pending", "?state=failed", "?state=failed&limit=1", "", "?state=lost", "?state=failed&limit=501", "?state=failed&cursor=x"))
	if g.chance(30) {
		g.call(admin, http.MethodPost, "/admin/callbacks/"+one(g, "evt-0123456789abcdef-{{created:0}}", "nonsense", "{{created:1}}")+"/redeliver", nil)
	}
}
