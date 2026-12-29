//go:build chaos && unix

package chaos

import (
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	producers = 2
	// withdrawers are further producers, who cancel every task they create.
	withdrawers = 3
	// sequencers are the producers of the ordered queue. Each has a concurrency key
	// of its own.
	sequencers = 3
	// slotsPerWorker is how many tasks one worker identity handles at once.
	slotsPerWorker = 3
	// patience bounds how long a create that names its task, or a cancel, is
	// sent again while its outcome stays unknown: long enough to outlast an
	// election, so that a retry is the first request a new leader sees.
	patience = 3 * time.Second
	// dedupKeys is small on purpose: creates must collide on a key.
	dedupKeys = 4
	// sharedKeys are the concurrency keys of commandKeyed, few for the same reason,
	// and sharedLimit how many tasks of one may be in progress.
	sharedKeys  = 3
	sharedLimit = 2
	// holdSeconds is the longest delay of a nacked task of the ordered queue.
	holdSeconds = 4
	// probeTimeout bounds one create of a probe.
	probeTimeout = 2 * time.Second
	// deadlineShare is the percentage of deliveries a worker finishes right
	// as their lease runs out.
	deadlineShare = 6
)

// shortestPause is how long the operator keeps a queue paused at least.
const shortestPause = 500 * time.Millisecond

// pausedCommands are the queues the operator pauses, the busiest one most
// often.
var pausedCommands = []string{commandMain, commandMain, commandDedup, commandTick, commandOrdered}

// stream returns a random source that depends only on the seed and on who
// asks for it, so one actor's choices do not shift with another's timing.
func stream(seed uint64, who string) *rand.Rand {
	h := fnv.New64a()
	_, _ = h.Write([]byte(who))
	return rand.New(rand.NewPCG(seed, h.Sum64()))
}

// between returns a duration in [low, high).
func between(rng *rand.Rand, low, high time.Duration) time.Duration {
	return low + time.Duration(rng.Int64N(int64(high-low)))
}

// picker chooses the node a client talks to. A client stays with a node
// while it answers and moves on when it does not, as a client behind a list
// of endpoints would; now and then it moves anyway, so that every node,
// leader or not, keeps receiving requests.
type picker struct {
	rng   *rand.Rand
	nodes []string
	at    int
}

func newPicker(rng *rand.Rand, nodes []string) *picker {
	return &picker{rng: rng, nodes: nodes, at: rng.IntN(len(nodes))}
}

func (p *picker) node() string {
	if p.rng.IntN(20) == 0 {
		p.move()
	}
	return p.nodes[p.at]
}

func (p *picker) move() { p.at = (p.at + 1 + p.rng.IntN(len(p.nodes)-1)) % len(p.nodes) }

// workload is the clients of a run: producers, some of whom cancel what they
// create and some of whom share concurrency keys, workers, a reader of each schedule
// and an operator who pauses queues.
type workload struct {
	api   *api
	seed  uint64
	nodes []string

	stopProducing chan struct{}
	stopWorking   chan struct{}
	// calm makes the workers finish every task they claim, for the drain.
	calm atomic.Bool
	// cancels says that the cluster has acknowledged a cancel. Before that a
	// node can run a release that does not know the status CANCELLED, and for
	// which a result with it is not a valid request.
	cancels atomic.Bool
	// callbacks is what the nodes have said about the callbacks they owe.
	callbacks atomic.Pointer[outbox]
	// fan is what the clients know of the topics with subscriptions.
	fan *fanned

	producing sync.WaitGroup
	working   sync.WaitGroup
	// late counts results that workers send after they let a lease expire.
	late sync.WaitGroup
	// probing counts the creates of probes that are still in flight.
	probing sync.WaitGroup

	// Every goroutine has its own client, so each keeps its own few
	// connections; probes holds one per node.
	clientsMu sync.Mutex
	clients   []*api
	probes    map[string]*api
}

// outbox is what the nodes say about the callbacks that the cluster owes.
type outbox struct {
	// ask are the nodes that have not said yet that the cluster keeps them. since is
	// when the last one had, and zero until then.
	ask   []string
	since time.Time
	// refused says that one of them has answered that it does not.
	refused bool
}

func startWorkload(a *api, seed uint64, nodes []string) *workload {
	w := &workload{
		api: a, seed: seed, nodes: nodes,
		stopProducing: make(chan struct{}), stopWorking: make(chan struct{}), probes: map[string]*api{}, fan: &fanned{},
	}
	w.callbacks.Store(&outbox{ask: nodes})
	for _, node := range nodes {
		w.probes[node] = w.client()
	}
	for p := range producers {
		w.producing.Add(1)
		go w.produce(p, w.client())
	}
	for p := range withdrawers {
		w.producing.Add(1)
		go w.withdraw(p, w.client())
	}
	w.producing.Add(1)
	go w.crowd(w.client())
	for _, command := range scheduleCommands {
		w.producing.Add(1)
		go w.watchSchedule(command, w.client())
	}
	w.producing.Add(2)
	go w.operate(w.client())
	go w.watchOutbox(w.client())
	for id := range workerCount {
		for slot := range slotsPerWorker {
			w.working.Add(1)
			go w.work(id, slot, w.client(), func() []string { return slices.Clone(workloadCommands) })
		}
	}
	return w
}

// startSequencers starts the producers of the ordered queue, once it is one.
func (w *workload) startSequencers() {
	for p := range sequencers {
		w.producing.Add(1)
		go w.sequence(p, w.client())
	}
}

// client returns a client for one goroutine of the workload.
func (w *workload) client() *api {
	c := w.api.session()
	w.clientsMu.Lock()
	w.clients = append(w.clients, c)
	w.clientsMu.Unlock()
	return c
}

// StopProducing ends the producers, the readers of the schedules, the operator and
// whoever asks for the outbox, and waits for their last requests.
func (w *workload) StopProducing() {
	close(w.stopProducing)
	w.producing.Wait()
}

// StopWorking ends the workers and waits for their last requests, the late
// results and the probes included. After it only callbacks can still come into the
// history.
func (w *workload) StopWorking() {
	close(w.stopWorking)
	w.working.Wait()
	w.late.Wait()
	w.probing.Wait()
	for _, c := range w.clients {
		c.close()
	}
}

func stopped(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// pause waits for d and reports false if stop closed first.
func pause(stop <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-stop:
		return false
	}
}

// produce creates tasks until told to stop. Half of the creates name their
// task, some carry an idempotency key, some come in pairs that share a
// deduplication key, some come together in a batch, and the rest are plain. A
// create that names its task or carries an idempotency key is sent again until it
// is acknowledged or rejected, and one in four is sent once more after that, as a
// client behind a retrying proxy would: the server must answer every copy with the
// one task of the create.
func (w *workload) produce(p int, api *api) {
	defer w.producing.Done()
	client := fmt.Sprintf("producer-%d", p+1)
	rng := stream(w.seed, client)
	pick := newPicker(rng, w.nodes)
	for n := 0; !stopped(w.stopProducing); n++ {
		logical := fmt.Sprintf("p%d-%06d", p+1, n)
		poison := rng.IntN(33) == 0
		switch roll := rng.IntN(100); {
		case roll < 50:
			w.createRetrying(api, client, pick, rng, createSpec{Logical: logical, Command: commandMain, TaskID: "t-" + logical, Poison: poison})
		case roll < 65:
			w.createRetrying(api, client, pick, rng, createSpec{Logical: logical, Command: commandMain, IdemKey: "i-" + logical, Poison: poison})
		case roll < 80:
			key := fmt.Sprintf("k%d", rng.IntN(dedupKeys))
			createOnce(api, client, pick, createSpec{Logical: logical, Command: commandDedup, DedupKey: key})
			createOnce(api, client, pick, createSpec{Logical: logical + "b", Command: commandDedup, DedupKey: key})
		case roll < 92:
			w.createTogether(api, client, pick, rng, logical)
		default:
			createOnce(api, client, pick, createSpec{Logical: logical, Command: commandMain, Poison: poison})
		}
		if !pause(w.stopProducing, between(rng, 30*time.Millisecond, 90*time.Millisecond)) {
			return
		}
	}
}

func createOnce(api *api, client string, pick *picker, spec createSpec) Op {
	op := api.Create(client, pick.node(), spec)
	if op.Outcome.Again() {
		pick.move()
	}
	return op
}

// createRetrying sends a create that names its task until the server
// answers it or the client loses patience, and now and then once more after
// the answer, to another node. The copies are the point: the server must
// answer each of them with the one task of the create.
func (w *workload) createRetrying(api *api, client string, pick *picker, rng *rand.Rand, spec createSpec) {
	send := func(node string) Op { return api.Create(client, node, spec) }
	if w.untilAnswered(pick, rng, send).Outcome == Ack {
		w.maybeOnceMore(pick, rng, send)
	}
}

// createTogether sends creates of all these kinds in one batch. The ones that a client
// may repeat are sent again, as a batch, until each of them has its answer, and now and
// then once more.
func (w *workload) createTogether(api *api, client string, pick *picker, rng *rand.Rand, logical string) {
	key := fmt.Sprintf("k%d", rng.IntN(dedupKeys))
	batch, repeated := make([]createSpec, 2+rng.IntN(7)), []createSpec(nil)
	for i := range batch {
		spec := createSpec{Logical: fmt.Sprintf("%s-%d", logical, i), Command: commandMain}
		switch rng.IntN(4) {
		case 0:
			spec.TaskID = "t-" + spec.Logical
		case 1:
			spec.IdemKey = "i-" + spec.Logical
		case 2:
			spec.Command, spec.DedupKey = commandDedup, key
		}
		if batch[i] = spec; spec.repeats() {
			repeated = append(repeated, spec)
		}
	}
	send := func(node string) Op {
		open, last := []createSpec(nil), Op{Outcome: Ack}
		for i, op := range api.CreateBatch(client, node, batch) {
			if op.Outcome.Again() && batch[i].repeats() {
				open, last = append(open, batch[i]), op
			}
		}
		batch = open
		return last
	}
	w.untilAnswered(pick, rng, send)
	if batch = repeated; len(batch) > 0 {
		w.maybeOnceMore(pick, rng, send)
	}
}

// maybeOnceMore sends one in four operations again after their answer, to
// another node.
func (w *workload) maybeOnceMore(pick *picker, rng *rand.Rand, send func(node string) Op) {
	if rng.IntN(4) == 0 && pause(w.stopProducing, between(rng, 0, 300*time.Millisecond)) {
		pick.move()
		w.untilAnswered(pick, rng, send)
	}
}

// untilAnswered sends an operation, each time to another node, until the server
// answers it or the client loses patience. It returns the last copy.
func (w *workload) untilAnswered(pick *picker, rng *rand.Rand, send func(node string) Op) Op {
	for started := time.Now(); ; {
		op := send(pick.node())
		if !op.Outcome.Again() {
			return op
		}
		pick.move()
		if !pause(w.stopProducing, between(rng, 20*time.Millisecond, 100*time.Millisecond)) || time.Since(started) >= patience {
			return op
		}
	}
}

// withdraw creates tasks until told to stop and cancels each of them soon
// afterwards: while it waits, while a worker holds it, or too late.
func (w *workload) withdraw(p int, api *api) {
	defer w.producing.Done()
	client := fmt.Sprintf("withdrawer-%d", p+1)
	rng := stream(w.seed, client)
	pick := newPicker(rng, w.nodes)
	for n := 0; !stopped(w.stopProducing); n++ {
		spec := unwanted(rng, fmt.Sprintf("w%d-%06d", p+1, n))
		if id := w.createUnwanted(api, client, pick, rng, spec); id != "" {
			// A delay is counted in whole seconds, so the longer wait ends as
			// often before the delay is over as after it.
			wait := between(rng, 0, 250*time.Millisecond)
			if spec.DelaySeconds > 0 {
				wait = between(rng, 0, time.Second)
			}
			if !pause(w.stopProducing, wait) {
				return
			}
			w.cancel(api, client, pick, rng, id)
		}
		if !pause(w.stopProducing, between(rng, 30*time.Millisecond, 90*time.Millisecond)) {
			return
		}
	}
}

// crowd creates tasks that share a concurrency key, more of them at a time than the
// limit of the key lets run, until told to stop.
func (w *workload) crowd(api *api) {
	defer w.producing.Done()
	const client = "crowd"
	rng := stream(w.seed, client)
	pick := newPicker(rng, w.nodes)
	for n := 0; !stopped(w.stopProducing); n++ {
		key, size := sharedKey(rng), sharedLimit+2+rng.IntN(3)
		for i := 0; i < size && !stopped(w.stopProducing); i++ {
			createOnce(api, client, pick, createSpec{Logical: fmt.Sprintf("c-%06d-%d", n, i), Command: commandKeyed, Key: key, KeyLimit: sharedLimit})
		}
		pause(w.stopProducing, between(rng, time.Second, 2*time.Second))
	}
}

func sharedKey(rng *rand.Rand) string { return fmt.Sprintf("shared-%d", rng.IntN(sharedKeys)+1) }

// sequence creates the tasks of one key of the ordered queue until told to stop. It
// waits for the answer to each before it sends the next one: only such creates have
// an order. They come in groups of three, so that a task that fails, or comes back,
// has others behind it, and the key catches up between two groups. The limits must
// make no difference.
func (w *workload) sequence(p int, api *api) {
	defer w.producing.Done()
	client := fmt.Sprintf("sequencer-%d", p+1)
	rng := stream(w.seed, client)
	pick := newPicker(rng, w.nodes)
	for n := 0; !stopped(w.stopProducing); n++ {
		logical := fmt.Sprintf("s%d-%06d", p+1, n)
		w.createRetrying(api, client, pick, rng, createSpec{
			Logical: logical, Command: commandOrdered, IdemKey: "i-" + logical,
			Key: fmt.Sprintf("line-%d", p+1), KeyLimit: rng.IntN(3), Poison: rng.IntN(20) == 0,
		})
		wait := between(rng, 50*time.Millisecond, 150*time.Millisecond)
		if n%3 == 2 {
			wait = between(rng, 2500*time.Millisecond, 4500*time.Millisecond)
		}
		pause(w.stopProducing, wait)
	}
}

// unwanted is a create of any kind that the workload has. Some of the tasks
// wait before anybody may claim them: while no node is down, a claim is faster
// than the cancel of a task that is ready at once.
func unwanted(rng *rand.Rand, logical string) createSpec {
	spec := createSpec{Logical: logical, Command: commandMain}
	if rng.IntN(3) == 0 {
		spec.DelaySeconds = 1
	}
	switch roll := rng.IntN(100); {
	case roll < 40:
		spec.TaskID = "t-" + logical
	case roll < 60:
		spec.IdemKey = "i-" + logical
	case roll < 80:
		spec.Command, spec.DedupKey = commandDedup, fmt.Sprintf("k%d", rng.IntN(dedupKeys))
	default:
		spec.Poison = rng.IntN(3) == 0
	}
	if spec.Command == commandMain && spec.TaskID == "" && rng.IntN(3) == 0 {
		// A cancel also has to give a place in line back, and room for a key.
		spec.Command, spec.Key, spec.KeyLimit = commandKeyed, sharedKey(rng), sharedLimit
	}
	return spec
}

// createUnwanted creates the task and returns the ID to cancel, or "" when the
// client does not know it. A client that named the task cancels it even if it
// never heard whether the create arrived.
func (w *workload) createUnwanted(api *api, client string, pick *picker, rng *rand.Rand, spec createSpec) string {
	send := func(node string) Op { return api.Create(client, node, spec) }
	var op Op
	if spec.repeats() {
		op = w.untilAnswered(pick, rng, send)
	} else {
		op = createOnce(api, client, pick, spec)
	}
	if op.Outcome == Ack {
		return op.Task.ID
	}
	return spec.TaskID
}

// cancel sends a cancel until the server answers it, and now and then once more
// after that. The second one asks for another reason, which must not replace
// the first.
func (w *workload) cancel(api *api, client string, pick *picker, rng *rand.Rand, id string) {
	ask := func() func(node string) Op {
		token := api.NewToken(client)
		return func(node string) Op { return api.Cancel(client, node, id, token) }
	}
	if w.untilAnswered(pick, rng, ask()).Outcome == Ack {
		w.cancels.Store(true)
		w.maybeOnceMore(pick, rng, ask())
	}
}

// watchSchedule reads the schedule of a command a few times per second, from
// every node in turn, to learn which task it recorded for which slot.
func (w *workload) watchSchedule(command string, api *api) {
	defer w.producing.Done()
	rng := stream(w.seed, "schedule "+command)
	for i := 0; !stopped(w.stopProducing); i++ {
		api.ReadSchedule(w.nodes[i%len(w.nodes)], command)
		if !pause(w.stopProducing, between(rng, 150*time.Millisecond, 350*time.Millisecond)) {
			return
		}
	}
}

// watchOutbox asks one node after another for the callbacks it owes, until each of
// them has answered. A node never goes back on that, because the cluster version it
// waits for only rises. Only a cluster that was lost and restored is asked again.
func (w *workload) watchOutbox(api *api) {
	defer w.producing.Done()
	for i := 0; pause(w.stopProducing, 250*time.Millisecond); i++ {
		known := w.callbacks.Load()
		if len(known.ask) == 0 {
			continue
		}
		node := known.ask[i%len(known.ask)]
		_, refused, err := api.CallbacksOwed(node)
		if err != nil {
			continue
		}
		next := &outbox{ask: known.ask, refused: known.refused || refused}
		if !refused {
			next.ask = slices.DeleteFunc(slices.Clone(known.ask), func(id string) bool { return id == node })
		}
		if len(next.ask) == 0 {
			next.since = time.Now()
		}
		w.callbacks.CompareAndSwap(known, next) // unless the cluster was lost meanwhile
	}
}

// operate pauses a queue, asks after a while whether that pause still stands,
// and resumes the queue, until told to stop. It finishes what it began, so every
// run has a pause.
func (w *workload) operate(api *api) {
	defer w.producing.Done()
	const client = "operator"
	rng := stream(w.seed, client)
	pick := newPicker(rng, w.nodes)
	for {
		commands := w.pausable()
		command := commands[rng.IntN(len(commands))]
		pauseIt := func(node string) Op { return api.PauseQueue(client, node, command) }
		if insist(pick, rng, pauseIt) {
			time.Sleep(between(rng, shortestPause, 2*time.Second))
			insist(pick, rng, pauseIt)
		}
		insist(pick, rng, func(node string) Op { return api.ResumeQueue(client, node, command) })
		if !pause(w.stopProducing, between(rng, time.Second, 3*time.Second)) {
			return
		}
	}
}

// insist sends a request to one node after another until the server answers it
// or the time is over in which the cluster has to recover from any fault. It
// reports whether the request was acknowledged.
func insist(pick *picker, rng *rand.Rand, send func(node string) Op) bool {
	for started := time.Now(); time.Since(started) < *flagRecovery; {
		if op := send(pick.node()); !op.Outcome.Again() {
			return op.Outcome == Ack
		}
		pick.move()
		time.Sleep(between(rng, 20*time.Millisecond, 100*time.Millisecond))
	}
	return false
}

// work claims tasks of the queues that it is told until told to stop, and does to
// each what a worker might: finish it, fail it, nack it, give it back, or stop
// answering.
func (w *workload) work(id, slot int, api *api, queues func() []string) {
	defer w.working.Done()
	client := fmt.Sprintf("%s.%d", workerName(id), slot+1)
	rng := stream(w.seed, client)
	pick := newPicker(rng, w.nodes)
	me := &worker{w: w, api: api, client: client, id: id, rng: rng, pick: pick}
	for !stopped(w.stopWorking) {
		commands := queues()
		if len(commands) == 0 {
			// A claim that names no command asks for all the worker may have.
			pause(w.stopWorking, 200*time.Millisecond)
			continue
		}
		// The server serves the commands of a claim in order; shuffling
		// keeps a busy command from starving the others.
		rng.Shuffle(len(commands), func(i, j int) { commands[i], commands[j] = commands[j], commands[i] })
		op, got := api.Claim(client, pick.node(), id, commands)
		if op.Outcome.Again() {
			pick.move()
			pause(w.stopWorking, between(rng, 40*time.Millisecond, 120*time.Millisecond))
			continue
		}
		if got != nil {
			me.handle(got)
		}
	}
}

// worker is one goroutine that claims tasks under a worker identity.
type worker struct {
	w      *workload
	api    *api
	client string
	id     int
	rng    *rand.Rand
	pick   *picker
}

// handle does to a task what a worker might. A task that is poison is refused
// until it is dead-lettered, except in the queue of a subscription that comes and
// goes: a dead letter waits in its queue for good, and the server deletes no
// subscription while a task waits for it. The tasks of a subscription that is to be
// deleted are finished at once, so that its queue is empty for a moment.
func (k *worker) handle(c *claimed) {
	switch {
	case c.poison && !passing(c.task.Command):
		k.api.Nack(k.client, k.pick.node(), k.id, c, 0)
	case k.w.calm.Load() || c.poison || k.w.fan.unwanted(c.task.Command):
		k.finish(c, StatusCompleted)
	default:
		k.misbehave(c)
	}
}

func (k *worker) misbehave(c *claimed) {
	switch roll := k.rng.IntN(100); {
	case roll < deadlineShare:
		// Work until the lease is about to end, or has just ended, and
		// submit then: the result meets the requeue of the expired lease.
		time.Sleep(time.Until(c.sent.Add((leaseSeconds-1)*time.Second + between(k.rng, 0, 1600*time.Millisecond))))
		k.finish(c, StatusCompleted)
	case roll < 50:
		// Most work is quick; some takes a good part of the lease.
		work := between(k.rng, 0, 150*time.Millisecond)
		if k.rng.IntN(10) == 0 {
			work = between(k.rng, 300*time.Millisecond, 900*time.Millisecond)
		}
		time.Sleep(work)
		k.finish(c, StatusCompleted)
	case roll < 67:
		k.attend(c)
	case roll < 70:
		// Drop the task without having heard of a cancel. The server must
		// refuse that unless somebody has sent one.
		if !k.w.cancels.Load() || k.finish(c, StatusCancelled) == Rejected {
			k.finish(c, StatusCompleted)
		}
	case roll < 74:
		k.finish(c, k.failure(c))
	case roll < 84:
		k.api.Nack(k.client, k.pick.node(), k.id, c, k.delay(c))
	case roll < 92:
		k.api.Abandon(k.client, k.pick.node(), k.id, c)
	case roll < 96:
		// Stop answering: the lease expires and the task is redelivered.
	default:
		// Stop answering, then come back after the lease is gone and
		// submit anyway. The server must refuse unless nobody else holds
		// the task yet.
		node, token := k.pick.node(), k.api.NewToken(k.client)
		after := leaseSeconds*time.Second + between(k.rng, 300*time.Millisecond, 2500*time.Millisecond)
		k.w.late.Add(1)
		go func() {
			defer k.w.late.Done()
			time.Sleep(after)
			k.api.Result(k.client, node, k.id, c, StatusCompleted, token)
		}()
	}
}

// failure is the status of a result that reports a failure. The task is a dead
// letter then, which waits in its queue for good, so a worker of a subscription
// that comes and goes does not report one.
func (k *worker) failure(c *claimed) string {
	if passing(c.task.Command) {
		return StatusCompleted
	}
	return StatusFailed
}

// delay is for how many seconds nobody may claim a task that the worker nacks. One
// of the ordered queue keeps the tasks behind it waiting meanwhile, and half of them
// do so for longer than an election takes, so that a new leader has to know of it.
func (k *worker) delay(c *claimed) int {
	if c.task.Command == commandOrdered && k.rng.IntN(2) == 0 {
		return holdSeconds
	}
	return k.rng.IntN(2)
}

// attend works in steps and sends a heartbeat after each. When the server says
// that somebody wants the task cancelled, the worker mostly stops there; now and
// then it is about to finish and does so.
func (k *worker) attend(c *claimed) {
	for range 1 + k.rng.IntN(4) {
		time.Sleep(between(k.rng, 50*time.Millisecond, 250*time.Millisecond))
		beat := k.api.Heartbeat(k.client, k.pick.node(), k.id, c)
		switch {
		case beat.Outcome == Rejected:
			// The delivery is over, and the task with it for this worker.
			return
		case beat.Outcome.Again():
			k.pick.move()
		case beat.CancelRequested && k.rng.IntN(4) != 0:
			k.finish(c, StatusCancelled)
			return
		}
	}
	k.finish(c, StatusCompleted)
}

// finish submits a result and sends it again, with the same marker, until the
// server acknowledges or rejects it. It returns the outcome of the last copy.
func (k *worker) finish(c *claimed, status string) Outcome {
	token := k.api.NewToken(k.client)
	outcome := Unknown
	for range 3 {
		outcome = k.api.Result(k.client, k.pick.node(), k.id, c, status, token).Outcome
		if !outcome.Again() {
			break
		}
		k.pick.move()
		time.Sleep(between(k.rng, 50*time.Millisecond, 150*time.Millisecond))
	}
	return outcome
}

// Probe asks every node at once, again and again, to create a task, until
// one create is acknowledged or the bound passes. It reports how long the
// first acknowledgement took. Asking all nodes at once keeps a node that
// does not answer from hiding that another one already does.
func (w *workload) Probe(name string, bound time.Duration) (time.Duration, bool) {
	started := time.Now()
	acked := make(chan struct{}, len(w.nodes))
	done := make(chan struct{})
	for _, node := range w.nodes {
		w.probing.Add(1)
		go func() {
			defer w.probing.Done()
			for n := 0; !stopped(done) && time.Since(started) < bound; n++ {
				spec := createSpec{Logical: fmt.Sprintf("%s-%s-%d", name, node, n), Command: commandMain, Timeout: probeTimeout}
				if w.probes[node].Create("probe", node, spec).Outcome == Ack {
					acked <- struct{}{}
					return
				}
				pause(done, 100*time.Millisecond)
			}
		}()
	}
	defer close(done)
	select {
	case <-acked:
		return time.Since(started), true
	case <-time.After(bound + probeTimeout):
		return time.Since(started), false
	}
}
