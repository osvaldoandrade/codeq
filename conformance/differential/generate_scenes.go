package differential

import (
	"fmt"
	"net/http"
	"slices"
)

// delivery is a task that a worker should have got from a queue, in the answer to a step.
type delivery struct {
	queue, by string
	claim     int
}

// id names the task.
func (d delivery) id() string { return fmt.Sprintf("{{id:%d:0}}", d.claim) }

// work gives a worker something to report on.
func (g *generator) work() delivery {
	return g.workFrom(one(g, "render", "render", "orders", "mail", vault))
}

func (g *generator) workFrom(queue string) delivery {
	g.hands++
	wild := g.wild
	g.wild = false
	g.call(producer, http.MethodPost, tasksPath, g.createFieldsFor(queue))
	commands := []string{quoted(queue)}
	if g.chance(30) {
		commands = append(commands, quoted(g.command()))
	}
	by := one(g, worker, worker, second)
	claim := g.call(by, http.MethodPost, claimPath, fields{{"commands", list(commands)}})
	g.wild = wild
	return delivery{queue: queue, by: by, claim: claim}
}

// crowd gives a topic a limit and then has more workers ask than the limit has room for.
func (g *generator) crowd() {
	queue := one(g, "render", "orders", "mail")
	limit := one(g,
		`"maxConsumers":1`, `"maxConsumers":2`, `"ordered":true`, `"maxInFlightPerKey":1`, `"maxInFlightPerKey":2`,
		`"maxDispatchPerSecond":0.001,"dispatchBurst":2`)
	g.add(Op{As: admin, Method: http.MethodPut, Path: base + "/admin/topics/" + queue, Body: `{"priorityTiers":[0],"maxAttempts":3,` + limit + `}`})
	for range 3 {
		f := fields{{commandField, quoted(queue)}, {payloadField, g.payload()}}
		g.some(&f, 80, concurrencyField, `"c1"`)
		g.add(Op{As: producer, Method: http.MethodPost, Path: base + tasksPath, Body: g.withName(taskIDField, f).String()})
	}
	for range 3 {
		path, count := claimPath, ""
		if g.chance(25) {
			path, count = claimPath+"/batch", `,"count":2`
		}
		g.add(Op{As: one(g, worker, second), Method: http.MethodPost, Path: base + path, Body: fmt.Sprintf(`{"commands":[%q]%s}`, queue, count)})
	}
	g.hands += 2
	g.filled = append(g.filled, queue)
}

// divert has a task fail for good in a topic that sends such tasks on to another one. Often
// the copy fails there as well, and goes to a third topic, or finds that it has been in the
// topic that is next.
func (g *generator) divert() {
	queue := one(g, "render", "orders", "mail")
	topic := func(name, next string) {
		g.add(Op{As: admin, Method: http.MethodPut, Path: base + "/admin/topics/" + name, Body: `{"priorityTiers":[0],"maxAttempts":3` + next + `}`})
	}
	next := one(g, "", crypt, crypt, queue)
	switch next {
	case "":
		topic(grave, "")
	case crypt:
		topic(crypt, "")
		fallthrough
	default:
		topic(grave, fmt.Sprintf(`,"deadLetterTopicRef":%q`, next))
	}
	topic(queue, fmt.Sprintf(`,"deadLetterTopicRef":%q`, grave))
	g.finish(queue, failed)
	g.add(Op{As: reader, Method: http.MethodGet, Path: base + "/admin/queues/" + grave + "/tasks?state=ready"})
	if next != "" {
		claim := g.add(Op{As: worker, Method: http.MethodPost, Path: base + claimPath, Body: fmt.Sprintf(`{"commands":[%q]}`, grave)})
		g.add(Op{As: worker, Method: http.MethodPost, Path: fmt.Sprintf("%s/tasks/{{id:%d:0}}/result", base, claim), Body: failed})
		g.add(Op{As: reader, Method: http.MethodGet, Path: base + "/admin/queues/" + next + "/tasks?state=ready"})
	}
	if g.profile.streams {
		// Only this copy says through which queues it has come.
		g.add(Op{As: worker, Method: http.MethodPost, Path: base + claimPath, Body: fmt.Sprintf(`{"commands":[%q]}`, crypt)})
	}
}

// reuse has a second task take a deduplication key while the first one is with a worker, and
// then the first one come back and go out again, before the second one because of its
// priority. The key belongs to the second by then, as the last create shows.
func (g *generator) reuse() {
	create := func(priority int) {
		g.add(Op{
			As: producer, Method: http.MethodPost, Path: base + tasksPath,
			Body: fmt.Sprintf(`{"command":%q,"payload":%s,"deduplicationKey":"d3","priority":%d}`, twice, plain, priority),
		})
	}
	claim := Op{As: worker, Method: http.MethodPost, Path: base + claimPath, Body: fmt.Sprintf(`{"commands":[%q]}`, twice)}
	create(9)
	first := g.add(claim)
	create(0)
	g.add(Op{As: worker, Method: http.MethodPost, Path: fmt.Sprintf("%s/tasks/{{id:%d:0}}/%s", base, first, one(g, "nack", "abandon"))})
	g.add(claim)
	create(0)
	g.hands += 2
}

// endTwice has a task end, come back from the dead-letter queue and end again. Its producer
// hears of two events.
func (g *generator) endTwice() {
	queue := twice
	claim := Op{As: worker, Method: http.MethodPost, Path: base + claimPath, Body: fmt.Sprintf(`{"commands":[%q]}`, queue)}
	f := fields{{commandField, quoted(queue)}, {payloadField, plain}, {"webhook", hooks[0]}}
	g.add(Op{As: producer, Method: http.MethodPost, Path: base + tasksPath, Body: g.withName(taskIDField, f).String()})
	first := g.add(claim)
	end := Op{As: worker, Method: http.MethodPost, Path: fmt.Sprintf("%s/tasks/{{id:%d:0}}/result", base, first), Body: failed}
	g.add(end)
	g.add(Op{As: admin, Method: http.MethodPost, Path: fmt.Sprintf("%s/admin/tasks/{{id:%d:0}}/requeue", base, first)})
	g.add(claim)
	g.add(end)
}

// turnPages reads a listing entry by entry.
func (g *generator) turnPages() {
	state := one(g, "ready", delayed, dead, "completed", "failed", "cancelled")
	queue := g.fill(state)
	for range 2 {
		if state != dead { // fill has chosen the queue itself for that
			g.fillWith(queue, state)
		}
	}
	path := "/admin/queues/" + queue + "/tasks?limit=1&state=" + state
	page := g.get(admin, path)
	for range 2 {
		page = g.get(admin, fmt.Sprintf("%s&cursor={{cursor:%d}}", path, page))
	}
}

// leaveTraces has a worker say something about a task that is about to end. What a task keeps
// of it shows when the task comes back.
func (g *generator) leaveTraces(d delivery) {
	if g.chance(40) {
		g.add(Op{As: d.by, Method: http.MethodPost, Path: base + "/tasks/" + d.id() + "/progress", Body: `{"progress":{"processed":250}}`})
	}
}

// finish has a task of a queue end with a result.
func (g *generator) finish(queue, body string) {
	d := g.workFrom(queue)
	g.leaveTraces(d)
	g.hands--
	g.add(Op{As: d.by, Method: http.MethodPost, Path: base + "/tasks/" + d.id() + "/result", Body: body})
}

// bury has a task end in the dead-letter queue, and returns that queue.
func (g *generator) bury() string {
	d := g.work()
	g.leaveTraces(d)
	g.hands--
	how, body := "nack", `{"retryable":false}`
	if g.chance(50) {
		how, body = "result", failed
	}
	g.add(Op{As: d.by, Method: http.MethodPost, Path: base + "/tasks/" + d.id() + "/" + how, Body: body})
	return d.queue
}

// tryLater has a worker give a task back for a later attempt, when the server chooses the time.
func (g *generator) tryLater() {
	d := g.work()
	g.leaveTraces(d)
	g.hands--
	g.add(Op{As: d.by, Method: http.MethodPost, Path: base + "/tasks/" + d.id() + "/nack", Body: `{"backoff":true,"reason":"busy"}`})
}

// fill puts tasks into a queue, so that it has some in a state, and returns its name.
func (g *generator) fill(state string) string {
	queue := one(g, "render", "orders", "mail", vault)
	for range 1 + g.rng.IntN(3) {
		if state == dead {
			queue = g.bury()
			continue
		}
		g.fillWith(queue, state)
	}
	return queue
}

// fillWith puts a task into a queue that gets to a state, other than that of a dead letter.
func (g *generator) fillWith(queue, state string) {
	switch state {
	case "failed":
		g.finish(queue, failed)
	case "completed":
		g.finish(queue, done)
	default:
		g.wait(queue, state)
	}
}

// wait has a task wait in a queue, or end while it waits.
func (g *generator) wait(queue, state string) {
	wild := g.wild
	g.wild = false
	f := g.createFieldsFor(queue)
	if state == delayed {
		f = append(slices.DeleteFunc(f, func(one field) bool { return one.name == "delaySeconds" || one.name == "runAt" }), field{"delaySeconds", one(g, "600", "3600")})
	}
	n := g.call(producer, http.MethodPost, tasksPath, f)
	if state == "cancelled" {
		g.call(producer, http.MethodPost, fmt.Sprintf("/tasks/{{id:%d:0}}/cancel", n), nil)
	}
	g.wild = wild
}
