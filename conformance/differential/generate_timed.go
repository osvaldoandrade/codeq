package differential

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
)

// GenerateTimed turns a seed into a sequence in which time passes: leases and delays end,
// retries come back, schedules fire, tasks expire. Nothing of that can wait for its turn,
// so the sequence has many scenes, each in a queue of its own, and they all wait at the
// same time. A scene has rounds, and between two rounds passes the time in which
// everything that takes a second or two has happened on both servers.
func GenerateTimed(seed uint64) *Sequence {
	profile, cast := timed, scenes
	if seed%2 == 1 {
		profile, cast = expiring, []scene{deadlines, deadlines, deadlines, deadlines}
	}
	// #nosec G404 -- a seed has to give the same sequence every time.
	g := &generator{rng: rand.New(rand.NewPCG(seed, 1)), profile: profile}
	var rounds [][]Op
	for i, scene := range cast {
		for at, ops := range scene(g, fmt.Sprintf("s%d", i)) {
			if at == len(rounds) {
				rounds = append(rounds, nil)
			}
			rounds[at] = append(rounds[at], ops...)
		}
	}
	// Without a restart a server never reads its queues from the disk.
	restart := g.rng.IntN(2 * len(rounds))
	g.add(Op{Do: StepPass})
	for at, ops := range rounds {
		for _, op := range ops {
			op.Path = backwards.ReplaceAllStringFunc(op.Path, func(text string) string {
				var back int
				_, _ = fmt.Sscanf(text, "{{id:-%d:", &back)
				return fmt.Sprintf("{{id:%d:", len(g.ops)+1-back)
			})
			g.add(op)
		}
		if at == restart {
			g.add(Op{Do: StepRestart})
		}
		g.add(Op{Do: StepPass, Seconds: roundSeconds})
	}
	g.add(Op{Do: StepRest})
	g.lookBack()
	return &Sequence{Seed: seed, Profile: profile.Name, Ops: g.ops}
}

// backwards is how a scene names a step of its own, which has no number yet: {{id:-3:0}} is
// the first ID in the answer to the step three before this one.
var backwards = regexp.MustCompile(`\{\{id:-\d+:`)

// roundSeconds is the time between two rounds, and up to a second and a quarter more. A
// lease of one second has run out after it, and the reaper, which looks every two seconds,
// has seen it or does so in a moment, see takenBack. With the pause before the retry it takes
// two rounds.
const roundSeconds = 3

// scene gets a name for its queue, and for everything else of its own.
type scene func(g *generator, q string) [][]Op

// scenes has those with a schedule first: a round begins a quarter of a second after the
// slots, and they have to be done before the next ones. Those who wait come last.
var scenes = []scene{
	fires, fires, overlaps, paced, paced, delays, delays, lostLease, lostLease, retries, retries, retention, retention, brokenWebhook,
	cancelled, cancelled, inOrder, inOrder, oneAtATime, oneAtATime, lostInBatch, waitingResult, waitingClaim,
}

func put(path, body string) Op {
	return Op{As: admin, Method: http.MethodPut, Path: base + "/admin/" + path, Body: body}
}

func look(path string) Op { return Op{As: admin, Method: http.MethodGet, Path: base + path} }

// createIn creates a task with an ID that the scene knows. more are other fields of it.
func createIn(q, id, more string) Op {
	return Op{As: producer, Method: http.MethodPost, Path: base + tasksPath, Body: fmt.Sprintf(`{"command":%q,"taskId":"{{run}}.%s.%s","payload":{"id":%q}%s}`, q, q, id, id, more)}
}

func claimFrom(as, q string, lease int) Op {
	return Op{As: as, Method: http.MethodPost, Path: base + claimPath, Body: fmt.Sprintf(`{"commands":[%q],"leaseSeconds":%d}`, q, lease)}
}

func tell(as, q, id, what, body string) Op {
	return Op{As: as, Method: http.MethodPost, Path: fmt.Sprintf("%s/tasks/{{run}}.%s.%s/%s", base, q, id, what), Body: body}
}

func task(q, id string) Op { return look(fmt.Sprintf("/tasks/{{run}}.%s.%s", q, id)) }

func tasksOf(q, state string) Op { return look("/admin/queues/" + q + "/tasks?state=" + state) }

const (
	done   = `{"status":"COMPLETED","result":{"ok":true}}`
	failed = `{"status":"FAILED","error":"no disk"}`
)

// delays has tasks that become visible later, and one that does not in the first round.
func delays(g *generator, q string) [][]Op {
	return [][]Op{
		{
			createIn(q, "a", one(g, `,"delaySeconds":1`, `,"runAt":"{{now+1}}"`, `,"runAt":"{{nano+1}}"`)),
			createIn(q, "b", `,"priority":`+one(g, "0", "5")+`,"delaySeconds":2`),
			createIn(q, "c", `,"delaySeconds":7`),
			look("/admin/queues/" + q), tasksOf(q, "delayed"), claimFrom(worker, q, 60),
		},
		{look("/admin/queues/" + q), tasksOf(q, "delayed"), claimFrom(worker, q, 60), claimFrom(worker, q, 60), claimFrom(worker, q, 60), tell(worker, q, "a", "result", done), tell(worker, q, "b", "result", done)},
		{},
		{claimFrom(worker, q, 60), tell(worker, q, "c", "result", done), look("/admin/queues/" + q)},
	}
}

// lostLease has a worker that says nothing any more.
func lostLease(g *generator, q string) [][]Op {
	attempts := 1 + g.rng.IntN(2)
	return [][]Op{
		{
			put("topics/"+q, one(g, `{"priorityTiers":[0],"maxAttempts":3}`, `{"priorityTiers":[0],"maxAttempts":3,"deadLetterTopicRef":"`+q+`-dead"}`)),
			createIn(q, "a", fmt.Sprintf(`,"maxAttempts":%d`, attempts)), claimFrom(worker, q, 1), tell(worker, q, "a", "progress", `{"progress":1}`),
		},
		{tell(worker, q, "a", "heartbeat", ""), tell(worker, q, "a", "result", done)},
		{claimFrom(second, q, 1), task(q, "a")},
		{},
		{task(q, "a"), tasksOf(q, "dlq"), tasksOf(q+"-dead", "ready"), look("/admin/queues/" + q)},
	}
}

// retries has a task that a worker gives back until it has no attempts left.
func retries(g *generator, q string) [][]Op {
	policy := one(g, `{"policy":"fixed","baseSeconds":1,"maxSeconds":1}`, `{"policy":"linear","baseSeconds":1,"maxSeconds":2}`, `{"policy":"exponential","baseSeconds":1,"maxSeconds":2}`)
	return [][]Op{
		{
			put("topics/"+q, `{"priorityTiers":[0,1],"maxAttempts":2,"retry":`+policy+`,"deadLetterTopicRef":"`+q+`-dead"}`),
			createIn(q, "a", ""), createIn(q, "b", `,"maxDeferrals":1,"priority":1`), claimFrom(worker, q, 60), claimFrom(worker, q, 60),
			tell(worker, q, "a", "nack", `{"backoff":true,"reason":"later"}`), tell(worker, q, "b", one(g, "defer", "nack"), `{"delaySeconds":1}`), tasksOf(q, "delayed"),
		},
		{claimFrom(worker, q, 60), claimFrom(worker, q, 60), tell(worker, q, "a", "nack", `{"backoff":true}`), tell(worker, q, "b", one(g, "defer", "nack"), `{"delaySeconds":1}`), task(q, "a"), tasksOf(q, "dlq")},
		{tasksOf(q+"-dead", "ready"), Op{As: admin, Method: http.MethodPost, Path: base + "/admin/queues/" + q + "/dlq/requeue"}, claimFrom(worker, q, 1), claimFrom(worker, q+"-dead", 1)},
	}
}

// retention has tasks that are kept for a second after their end.
func retention(g *generator, q string) [][]Op {
	once := Op{As: producer, Method: http.MethodPost, Path: base + tasksPath, Body: fmt.Sprintf(`{"command":%q,"payload":1,"deduplicationKey":%q}`, q, q)}
	return [][]Op{
		{
			put("topics/"+q, `{"priorityTiers":[0],"maxAttempts":3,"retentionSeconds":1,"dlqRetentionSeconds":`+one(g, "1", "7", "600")+`}`),
			createIn(q, "a", ""), createIn(q, "b", `,"maxAttempts":1`), once,
			claimFrom(worker, q, 60), claimFrom(worker, q, 60), claimFrom(worker, q, 60),
			tell(worker, q, "a", "result", done), tell(worker, q, "b", "result", failed),
			{As: worker, Method: http.MethodPost, Path: base + "/tasks/{{id:-3:0}}/result", Body: done},
			once, tasksOf(q, "completed"),
		},
		{{As: admin, Method: http.MethodPost, Path: base + "/admin/tasks/cleanup"}, task(q, "a"), task(q, "b"), look("/tasks/{{run}}." + q + ".a/result"), createIn(q, "a", "")},
		{{As: admin, Method: http.MethodPost, Path: base + "/admin/tasks/cleanup"}, task(q, "b"), tasksOf(q, "completed"), tasksOf(q, "dlq"), look("/admin/queues/" + q)},
	}
}

// A slot of these schedules never lies in the last second before a round. The runner of the
// Go server looks at every full second, but sometimes a moment too early. Then it finds the
// slot a second later, and with the default policy all later slots of "@every" move by that
// second. So there is one slot between two rounds with that policy, three seconds after the
// first of them.
const everyThree = "@every 3s"

// fires has a schedule that is stopped and goes on.
func fires(g *generator, q string) [][]Op {
	rule := fmt.Sprintf(`"cron":%q,"command":%q,"payload":{"n":1}%s`, everyThree, q,
		one(g, "", `,"catchUp":{"policy":"all","max":2}`, `,"catchUp":{"policy":"none"}`, `,"priority":3,"maxAttempts":1`))
	return [][]Op{
		{put("schedules/"+q, "{"+rule+"}"), look("/admin/schedules/" + q)},
		{put("schedules/"+q, `{"paused":true,`+rule+"}"), look("/admin/schedules/" + q), look("/admin/queues/" + q)},
		{claimFrom(worker, q, 1), put("schedules/"+q, "{"+rule+"}")},
		{{As: admin, Method: http.MethodDelete, Path: base + "/admin/schedules/" + q}, look("/admin/queues/" + q)},
	}
}

// overlaps has a schedule that holds a slot back if its last task is not finished.
func overlaps(g *generator, q string) [][]Op {
	rule := fmt.Sprintf(`"cron":%q,"command":%q,"payload":null,"overlap":"skip","catchUp":{"policy":"all","max":2}`, everyThree, q)
	return [][]Op{
		{put("schedules/"+q, "{"+rule+"}")},
		{look("/admin/schedules/" + q), claimFrom(worker, q, 1), {As: worker, Method: http.MethodPost, Path: base + "/tasks/{{id:-1:0}}/" + one(g, "result", "heartbeat"), Body: done}},
		{put("schedules/"+q, `{"paused":true,`+rule+"}"), look("/admin/schedules/" + q), look("/admin/queues/" + q)},
	}
}

// deadlines has tasks that are worth nothing after a time.
func deadlines(g *generator, q string) [][]Op {
	soon, again := `,"expiresAt":"{{now+2}}"`, createIn(q, "a", `,"expiresAt":"{{now+900}}"`)
	return [][]Op{
		{
			put("topics/"+q, `{"priorityTiers":[0],"maxAttempts":3,"absoluteExpiry":true,"retentionSeconds":`+one(g, "1800", "3600")+`,"maxInFlightPerKey":1}`),
			createIn(q, "a", soon), createIn(q, "b", soon), createIn(q, "c", `,"expiresAt":"{{now+900}}"`), createIn(q, "d", soon+`,"delaySeconds":1`),
			claimFrom(worker, q, one(g, 1, 60)), look("/admin/queues/" + q), task(q, "b"),
		},
		{task(q, "a"), task(q, "b"), tell(worker, q, "a", "result", done), tell(worker, q, "a", "heartbeat", ""), again, look("/admin/queues/" + q), tasksOf(q, "ready"), claimFrom(worker, q, 60), claimFrom(worker, q, 60), tell(worker, q, "c", "result", done)},
	}
}

// brokenWebhook has a webhook that never takes the callback. It lists those that have failed,
// so there is one such scene.
func brokenWebhook(g *generator, q string) [][]Op {
	hook := fmt.Sprintf(`,"webhook":"{{hook}}/%s/{{run}}/%s"`, one(g, "broken", "moved"), q)
	return [][]Op{
		{createIn(q, "a", hook), claimFrom(worker, q, 60), tell(worker, q, "a", "result", one(g, done, failed)), createIn(q, "b", hook), tell(producer, q, "b", "cancel", "")},
		{},
		{
			{Do: StepDeliver},
			look("/admin/callbacks?state=failed&limit=1"), look("/admin/callbacks?state=failed&limit=500"),
			{As: admin, Method: http.MethodPost, Path: base + "/admin/callbacks/{{callback:0}}/redeliver"},
			{Do: StepDeliver},
		},
	}
}

// paced has a topic that gives out a task a second.
func paced(g *generator, q string) [][]Op {
	return [][]Op{
		{
			put("topics/"+q, `{"priorityTiers":[0],"maxAttempts":3,"maxDispatchPerSecond":1,"dispatchBurst":`+one(g, "1", "2")+`}`), createIn(q, "a", ""), createIn(q, "b", ""), createIn(q, "c", ""), createIn(q, "d", ""),
			claimFrom(worker, q, 60), claimFrom(worker, q, 60), claimFrom(worker, q, 60),
		},
		{{As: worker, Method: http.MethodPost, Path: base + "/tasks/claim/batch", Body: fmt.Sprintf(`{"commands":[%q],"count":3,"leaseSeconds":60}`, q)}, claimFrom(worker, q, 60), look("/admin/queues/" + q)},
		{tell(worker, q, "a", "result", done), tell(worker, q, "b", "result", done), tell(worker, q, "c", "result", done), tell(worker, q, "d", "abandon", "")},
	}
}

// waitingClaim has claims that are there before their task is. The waits that take time are
// in the last round, because they would move the others.
func waitingClaim(_ *generator, q string) [][]Op {
	wait := func(seconds int) Op {
		return Op{As: worker, Method: http.MethodPost, Path: base + claimPath, Do: StepBegin, Body: fmt.Sprintf(`{"commands":[%q],"leaseSeconds":60,"waitSeconds":%d}`, q, seconds)}
	}
	change := func(what string) Op {
		return Op{As: admin, Method: http.MethodPost, Path: base + "/admin/queues/" + q + "/" + what}
	}
	return [][]Op{
		{wait(10), createIn(q, "a", ""), {Do: StepEnd}, tell(worker, q, "a", "result", done)},
		{},
		{},
		{},
		{
			wait(1),
			{Do: StepEnd},
			wait(10), createIn(q, "b", `,"delaySeconds":1`),
			{Do: StepEnd},
			tell(worker, q, "b", "result", done),
			change("pause"), wait(10), createIn(q, "c", ""), change("resume"),
			{Do: StepEnd},
			tell(worker, q, "c", "result", done),
		},
	}
}

// waitingResult has a producer who waits for the result.
func waitingResult(g *generator, q string) [][]Op {
	wait := func(id string, seconds int) Op {
		return Op{As: producer, Method: http.MethodGet, Path: fmt.Sprintf("%s/tasks/{{run}}.%s.%s/result?waitSeconds=%d", base, q, id, seconds), Do: StepBegin}
	}
	return [][]Op{
		{createIn(q, "a", ""), claimFrom(worker, q, 60), wait("a", 10), tell(worker, q, "a", "result", one(g, done, failed)), {Do: StepEnd}},
		{},
		{},
		{},
		{createIn(q, "b", ""), wait("b", 1), {Do: StepEnd}},
	}
}

// cancelled has a task that is cancelled while its worker is lost.
func cancelled(g *generator, q string) [][]Op {
	return [][]Op{
		{createIn(q, "a", one(g, "", `,"maxAttempts":1`)), claimFrom(worker, q, 1), tell(producer, q, "a", "cancel", `{"reason":"enough"}`), task(q, "a")},
		{},
		{task(q, "a"), look("/tasks/{{run}}." + q + ".a/result"), tasksOf(q, "cancelled"), claimFrom(worker, q, 1)},
	}
}

// inOrder has a queue that gives out the next task when the one before it is finished.
func inOrder(g *generator, q string) [][]Op {
	return [][]Op{
		{
			put("topics/"+q, `{"priorityTiers":[0],"ordered":true,"maxAttempts":`+one(g, "1", "2")+`}`), createIn(q, "a", ""), createIn(q, "b", one(g, "", `,"delaySeconds":1`)), createIn(q, "c", ""),
			claimFrom(worker, q, 1), claimFrom(second, q, 1),
		},
		{},
		{claimFrom(second, q, 60), claimFrom(second, q, 60), tell(second, q, "a", "result", done), tell(second, q, "b", "result", done), claimFrom(second, q, 60), claimFrom(second, q, 60)},
		{tell(second, q, "a", "result", done), tell(second, q, "b", "result", done), tell(second, q, "c", "result", done), look("/admin/queues/" + q)},
	}
}

// oneAtATime has tasks that share a key, of which a lost one holds the room.
func oneAtATime(g *generator, q string) [][]Op {
	key := one(g, `,"concurrencyKey":"k"`, `,"concurrencyKey":"k","concurrencyLimit":1`)
	return [][]Op{
		{
			put("topics/"+q, `{"priorityTiers":[0],"maxAttempts":3,"maxInFlightPerKey":1}`), createIn(q, "a", key), createIn(q, "b", key), createIn(q, "c", key+`,"delaySeconds":1`), createIn(q, "d", ""),
			claimFrom(worker, q, 1), claimFrom(worker, q, 60), claimFrom(worker, q, 60), look("/admin/queues/" + q),
		},
		{},
		{claimFrom(second, q, 60), claimFrom(second, q, 60), tell(second, q, "a", "result", done), tell(second, q, "b", "result", done), claimFrom(second, q, 60), tell(worker, q, "d", "result", done)},
		{tell(second, q, "a", "result", done), tell(second, q, "b", "result", done), tell(second, q, "c", "result", done)},
	}
}

// lostInBatch has a worker who loses several tasks of a topic with a limit for its workers.
func lostInBatch(g *generator, q string) [][]Op {
	batch := Op{As: worker, Method: http.MethodPost, Path: base + "/tasks/claim/batch", Body: fmt.Sprintf(`{"commands":[%q],"count":3,"leaseSeconds":1}`, q)}
	kept := one(g, "a", "b")
	return [][]Op{
		{put("topics/"+q, `{"priorityTiers":[0,5,9],"maxAttempts":3,"maxConsumers":2}`), createIn(q, "a", `,"priority":5`), createIn(q, "b", `,"priority":9`), createIn(q, "c", ""), createIn(q, "d", ""), batch, batch, tell(worker, q, kept, "heartbeat", `{"extendSeconds":60}`)},
		{},
		{batch, look("/admin/queues/" + q), tell(worker, q, kept, "abandon", "")},
	}
}
