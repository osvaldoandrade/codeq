package differential

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// overShards are steps that need many tasks to show what servers with several shards do.
var overShards = []choice{
	{6, (*generator).claimFromShards},
	{5, (*generator).listShards},
	{4, (*generator).drainShards},
	{4, (*generator).finishOverShards},
	{2, (*generator).limitOverShards},
}

// generateSharded turns a seed into a sequence for servers with two or four shards.
func generateSharded(seed uint64) *Sequence {
	return Generate(seed, []*Profile{halves, quarters}[seed/blockSize%2])
}

// generateStreamed turns a seed into a sequence for servers whose streams are used.
func generateStreamed(seed uint64) *Sequence {
	return Generate(seed, []*Profile{streamed, streamedHalves}[seed/blockSize%2])
}

// needsName reports whether a request creates tasks that need a name, see withName. Its body
// has to stay readable then.
func (g *generator) needsName(path string) bool {
	return g.profile.named() && (path == tasksPath || path == tasksPath+"/batch" || strings.HasSuffix(path, "/publish"))
}

// newName returns an ID that no other step uses.
func (g *generator) newName() string {
	g.unnamed++
	return fmt.Sprintf("{{run}}.auto-%d", g.unnamed)
}

// named reports whether every task has a name that the sequence has given it.
func (p *Profile) named() bool { return p.shards > 1 || p.streams }

// withName gives a task an ID if nothing else in the fields says which one it is. Among
// several shards the server would take a random ID, and the two servers would have the task
// on different shards. And a client that gets no ID chooses one by itself, so that it can send
// the create again. name is the field for the ID.
func (g *generator) withName(name string, f fields) fields {
	if !g.profile.named() {
		return f
	}
	has := func(name string) bool {
		return slices.ContainsFunc(f, func(one field) bool { return one.name == name && one.value != `""` })
	}
	if has(name) || has(idempotencyField) || has(deduplicationField) {
		return f
	}
	if name == taskIDField && has(concurrencyField) && g.profile.shards > 1 {
		// The key chooses the shard of a task, and no ID goes with it. For a message it
		// chooses nothing: its copies are named after it.
		if !g.profile.streams {
			return f
		}
		name = idempotencyField
	}
	f = slices.DeleteFunc(f, func(one field) bool { return one.name == name })
	return append(f, field{name, quoted(g.newName())})
}

// leftToChance reports whether a step creates a task or a message for which nothing says on
// which shard it goes, so that each server takes another one.
func leftToChance(op *Op) bool {
	type item struct {
		Command, TaskID, MessageID, IdempotencyKey, DeduplicationKey, ConcurrencyKey string
	}
	path := strings.TrimPrefix(op.Path, base)
	message := strings.HasSuffix(path, "/publish")
	if op.Method != http.MethodPost || !message && path != tasksPath && path != tasksPath+"/batch" {
		return false
	}
	var body struct {
		item
		Tasks []item
	}
	if json.Unmarshal([]byte(op.Body), &body) != nil {
		return false // nothing is created
	}
	items := body.Tasks
	if path != tasksPath+"/batch" {
		items = []item{body.item}
	}
	return slices.ContainsFunc(items, func(i item) bool {
		if message {
			return i.MessageID == "" && i.DeduplicationKey == ""
		}
		return i.Command != "" && i.TaskID+i.IdempotencyKey+i.DeduplicationKey+i.ConcurrencyKey == ""
	})
}

// spread puts tasks into a queue with one batch, one or two for each shard and more.
func (g *generator) spread(queue string) int {
	wild := g.wild
	g.wild = false
	count := min(one(g, 3, 4, 6, 8), g.profile.createBatch)
	items := make([]string, count)
	for i := range items {
		f := fields{{commandField, quoted(queue)}, {payloadField, fmt.Sprintf(`{"n":%d}`, i)}}
		g.some(&f, 50, "priority", "0", "5", "9")
		g.some(&f, 25, concurrencyField, `"c1"`, `"c2"`, `"c3"`, `"c4"`)
		g.some(&f, 30, "metadata", `{"region":"eu"}`, `{"region":"us"}`)
		g.some(&f, 15, attempts, "1")
		items[i] = g.withName(taskIDField, f).String()
	}
	g.filled = append(g.filled, queue)
	n := g.call(producer, http.MethodPost, "/tasks/batch", fields{{tasksField, list(items)}})
	g.wild = wild
	return n
}

func (g *generator) wideQueue() string { return one(g, "render", "render", "orders", "mail") }

// takeMany has a worker claim several tasks at once. More tasks than one shard has come from
// several of them, in the order of the shards.
func (g *generator) takeMany(as, queue string) int {
	return g.add(Op{
		As: as, Method: http.MethodPost, Path: base + claimPath + "/batch",
		Body: fmt.Sprintf(`{"commands":[%q],"count":%d}`, queue, min(one(g, 2, 3, 5, 6), g.profile.claimBatch)),
	})
}

func (g *generator) claimFromShards() {
	queue := g.wideQueue()
	g.spread(queue)
	g.takeMany(worker, queue)
	for range g.rng.IntN(3) {
		if g.chance(50) {
			g.add(Op{As: second, Method: http.MethodPost, Path: base + claimPath, Body: fmt.Sprintf(`{"commands":[%q]}`, queue)})
			continue
		}
		g.takeMany(second, queue)
	}
	g.hands += 3
}

// listShards reads a listing in short pages, which end within a shard and between two.
func (g *generator) listShards() {
	queue, state := g.wideQueue(), one(g, "ready", "ready", delayed, "inProgress", dead, "completed", "failed")
	batch := g.spread(queue)
	switch state {
	case "ready":
	case delayed:
		for range 3 {
			g.fillWith(queue, state)
		}
	case "inProgress":
		g.takeMany(worker, queue)
	default:
		g.finishMany(queue, state, g.takeMany(worker, queue))
	}
	if g.chance(20) { // a page goes on behind a task that is gone
		g.add(Op{As: admin, Method: http.MethodDelete, Path: fmt.Sprintf("%s/admin/tasks/{{id:%d:1}}", base, batch)})
	}
	path := fmt.Sprintf("/admin/queues/%s/tasks?state=%s&limit=%d%s", queue, state, one(g, 1, 2, 3), one(g, "", "", "", "&metadata.region=eu"))
	page := g.get(admin, path)
	for range 4 {
		page = g.get(admin, fmt.Sprintf("%s&cursor={{cursor:%d}}", path, page))
	}
}

// drainShards empties a queue in steps that end within a shard, paused or not.
func (g *generator) drainShards() {
	queue, state := g.wideQueue(), one(g, "ready", "ready", delayed, dead, dead)
	g.spread(queue)
	path := fmt.Sprintf("/admin/queues/%s/purge?state=%s&limit=%d", queue, state, one(g, 1, 2, 4))
	switch state {
	case delayed:
		for range 3 {
			g.fillWith(queue, state)
		}
	case dead:
		g.finishMany(queue, state, g.takeMany(worker, queue))
		if g.chance(50) {
			path = fmt.Sprintf("/admin/queues/%s/dlq/requeue?limit=%d", queue, one(g, 1, 2, 4))
		}
	}
	paused := g.chance(40)
	if paused {
		g.add(Op{As: admin, Method: http.MethodPost, Path: base + "/admin/queues/" + queue + "/pause"})
		g.takeMany(worker, queue)
	}
	for range 2 {
		g.add(Op{As: admin, Method: http.MethodPost, Path: base + path})
	}
	g.add(Op{As: admin, Method: http.MethodGet, Path: base + "/admin/queues/" + queue})
	if paused && g.chance(70) {
		g.add(Op{As: admin, Method: http.MethodPost, Path: base + "/admin/queues/" + queue + "/resume"})
		g.takeMany(worker, queue)
	}
}

// finishOverShards has one batch of results for tasks of several shards.
func (g *generator) finishOverShards() {
	queue := g.wideQueue()
	g.spread(queue)
	g.finishMany(queue, one(g, "completed", "failed", dead), g.takeMany(worker, queue))
}

// finishMany reports on the tasks of a claim. One report is wrong now and then, and the
// others have to get through.
func (g *generator) finishMany(queue, state string, claim int) {
	if state == dead {
		g.add(Op{As: admin, Method: http.MethodPut, Path: base + "/admin/topics/" + queue, Body: `{"priorityTiers":[0,5,9],"maxAttempts":3}`})
	}
	status := `"status":"COMPLETED","result":{"ok":true}`
	if state != "completed" {
		status = `"status":"FAILED","error":"broken"`
	}
	items := make([]string, min(4, g.profile.resultBatch))
	for i := range items {
		items[i] = fmt.Sprintf(`{"taskId":"{{id:%d:%d}}",%s}`, claim, i, status)
	}
	if g.chance(20) {
		items[1] = one(g, items[0], `{"taskId":"nobody-knows","status":"COMPLETED"}`)
	}
	g.add(Op{As: worker, Method: http.MethodPost, Path: base + "/tasks/batch/results", Body: `{"results":[` + strings.Join(items, ",") + "]}"})
}

// limitOverShards gives a queue a limit that no shard reaches with its own tasks alone.
func (g *generator) limitOverShards() {
	queue := g.wideQueue()
	g.add(Op{As: admin, Method: http.MethodPut, Path: base + "/admin/topics/" + queue, Body: `{"priorityTiers":[0,5,9],"maxAttempts":3,` +
		one(g, `"maxConsumers":2`, `"maxConsumers":3`, `"maxConsumers":5`, `"maxDispatchPerSecond":0.001,"dispatchBurst":3`, `"maxInFlightPerKey":1`) + `}`})
	g.spread(queue)
	claim := g.takeMany(worker, queue)
	g.takeMany(second, queue)
	g.add(Op{As: admin, Method: http.MethodGet, Path: base + "/admin/queues/" + queue})
	g.add(Op{As: worker, Method: http.MethodPost, Path: fmt.Sprintf("%s/tasks/{{id:%d:0}}/result", base, claim), Body: done})
	g.takeMany(second, queue)
	g.hands += 2
}
