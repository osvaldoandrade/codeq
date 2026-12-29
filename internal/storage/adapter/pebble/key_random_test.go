package pebble

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds a queue with concurrency keys to what its store implies. A test
// does one random thing after the other to the tasks of the queue. After each of
// them it reads the store, which knows nothing of lines, and compares the memory
// of the repository with it: the invariants that key_lines.go numbers. It also
// predicts from the store alone which task the next claim has to take.

const worldCmd = domain.Command("key-world")

// restlessLeader is a worldLeader that the test can keep from writing.
type restlessLeader struct {
	*worldLeader
	refuses atomic.Bool
}

func (l *restlessLeader) Replicate(repr []byte) error {
	if l.refuses.Load() {
		return errRefused
	}
	return l.worldLeader.Replicate(repr)
}

func newRestlessLeader(t *testing.T, db *DB) *restlessLeader {
	t.Helper()
	leader := &restlessLeader{worldLeader: newWorldLeader(t, db)}
	db.AttachReplicator(leader)
	return leader
}

// keyWorld is the queue under test. Its clock moves only when the test says so.
type keyWorld struct {
	*changeFixture
	t       *testing.T
	rng     *rand.Rand
	dir     string
	hintCap int
	leader  *restlessLeader
	book    *policyBook
	policy  queuetopic.Policy
	created int
	bodies  map[string]storedBody // the bodies that were read last, by task
	inHand  map[string]bool       // tasks an administrator has in hand
	// late are the tasks without a key whose hint may be at the end of its queue,
	// because a claim that took it could not write.
	late map[string]bool
	log  []string

	// always is set when the queue is ordered from the start to the end. Then
	// place has the number of each task in the order of the creates, and started
	// the tasks that have been claimed.
	always  bool
	place   map[string]int
	started map[string]bool
}

func newKeyWorld(t *testing.T, seed uint64) *keyWorld {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 777))
	w := &keyWorld{
		changeFixture: &changeFixture{countFixture: &countFixture{}, t: t},
		t:             t, rng: rng, dir: t.TempDir(),
		hintCap: []int{1, 2, 3, 6, 15, 1000}[rng.IntN(6)],
		book:    &policyBook{policies: map[string]queuetopic.Policy{}},
		inHand:  map[string]bool{}, late: map[string]bool{},
		always: rng.IntN(3) == 0, place: map[string]int{}, started: map[string]bool{},
	}
	w.start()
	w.choosePolicy()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("seed %d, hint cap %d, always ordered %v; the last steps:", seed, w.hintCap, w.always)
			for _, line := range w.log[max(0, len(w.log)-40):] {
				t.Log(line)
			}
		}
		w.stop()
	})
	return w
}

// start opens the store and gives it a repository, as a restart does.
func (w *keyWorld) start() {
	w.t.Helper()
	db, err := Open(Options{Path: w.dir})
	if err != nil {
		w.t.Fatal(err)
	}
	w.leader = newRestlessLeader(w.t, db)
	db.SetTopicPolicyReader(w.book)
	base := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	w.serve(db, w.hintCap, func() time.Time { return base.Add(w.skew) })
	clear(w.inHand)
	clear(w.late)
}

func (w *keyWorld) stop() { _ = w.db.Close() }

// ---------- what the store says ----------

// worldTask is a waiting or running task as the store has it.
type worldTask struct {
	id, key string
	limit   int
	prio    int
	seq     uint64
	held    bool
}

// storedBody is a task and the text it was decoded from.
type storedBody struct {
	text string
	task *domain.Task
}

// worldState is the queue as the store has it.
type worldState struct {
	ready, running, delayed []worldTask // the ready ones in the order of their turns
	policy                  queuetopic.Policy
	inHand                  map[string]bool
	used                    map[string]int // the room taken in each key
}

func (w *keyWorld) read() *worldState {
	w.t.Helper()
	s := &worldState{policy: w.policy, inHand: w.inHand, used: map[string]int{}}
	tasks := map[domain.QueueState]*[]worldTask{
		domain.QueueStateReady: &s.ready, domain.QueueStateInProgress: &s.running, domain.QueueStateDelayed: &s.delayed,
	}
	bodies, err := w.db.Iter(KeyTask(""), prefixUpper(KeyTask("")))
	if err != nil {
		w.t.Fatal(err)
	}
	defer bodies.Close()
	err = w.db.eachEntry(func(entry queuekey.Entry, value []byte) {
		note := readNote(value)
		task := worldTask{id: string(entry.ID), key: note.key, limit: note.limit, prio: entry.Priority, seq: entry.Order, held: note.held}
		if stored := w.body(bodies, task.id); stored.ConcurrencyKey != note.key || (entry.State == domain.QueueStateReady && stored.ConcurrencyLimit != note.limit) {
			w.t.Fatalf("the entry of %s says %+v and the task has the key %q with the limit %d", task.id, note, stored.ConcurrencyKey, stored.ConcurrencyLimit)
		}
		*tasks[entry.State] = append(*tasks[entry.State], task)
	}, slices.Collect(maps.Keys(tasks))...)
	if err != nil {
		w.t.Fatal(err)
	}
	slices.SortFunc(s.ready, func(a, b worldTask) int { return cmp.Or(cmp.Compare(b.prio, a.prio), cmp.Compare(a.seq, b.seq)) })
	for _, task := range s.running {
		s.used[task.key]++
	}
	for _, task := range s.delayed {
		if task.held && s.policy.Ordered {
			s.used[task.key]++
		}
	}
	return s
}

// body returns the task as it is stored, from an iterator over all bodies. The test
// reads the whole queue twice for each step. Most of its time would go into opening
// an iterator for each task, for which Pebble records a stack trace under the race
// detector, and into decoding bodies that have not changed.
func (w *keyWorld) body(bodies *pebbledb.Iterator, id string) *domain.Task {
	w.t.Helper()
	if !bodies.SeekGE(KeyTask(id)) || !bytes.Equal(bodies.Key(), KeyTask(id)) {
		w.t.Fatalf("%s has no body: %v", id, bodies.Error())
	}
	text := bodies.Value()
	last, seen := w.bodies[id]
	if !seen || last.text != string(text) {
		task, ok := decodeTask(text)
		if !ok {
			w.t.Fatalf("the body of %s does not decode: %s", id, text)
		}
		if last = (storedBody{string(text), task}); w.bodies == nil {
			w.bodies = map[string]storedBody{}
		}
		w.bodies[id] = last
	}
	return last.task
}

// startable returns the ready tasks a claim may take, in the order of their
// turns. Only the first task of a key at each priority is one of them, and it
// needs room by its own limit.
func (s *worldState) startable() []worldTask {
	type line struct {
		key  string
		prio int
	}
	passed := map[line]bool{}
	return slices.DeleteFunc(slices.Clone(s.ready), func(task worldTask) bool {
		l := line{task.key, task.prio}
		behind := passed[l]
		passed[l] = task.key != ""
		return behind || (task.key != "" && (s.inHand[task.id] || s.used[task.key] >= s.limitOf(task)))
	})
}

// start moves a task to the running ones, if a claim may take it.
func (s *worldState) start(id string) bool {
	tasks := s.startable()
	at := slices.IndexFunc(tasks, func(task worldTask) bool { return task.id == id })
	if at < 0 {
		return false
	}
	s.used[tasks[at].key]++
	s.ready = slices.DeleteFunc(s.ready, func(task worldTask) bool { return task.id == id })
	return true
}

func (s *worldState) limitOf(task worldTask) int {
	switch {
	case s.policy.Ordered:
		return 1
	case task.limit > 0:
		return task.limit
	default:
		return max(1, s.policy.MaxInFlightPerKey)
	}
}

// ---------- what has to hold ----------

// check compares the memory of the repository with the store.
func (w *keyWorld) check() {
	w.t.Helper()
	if err := w.repo.ensureLeaderDispatch(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	s := w.read()
	w.repo.dispatchMu.Lock()
	defer w.repo.dispatchMu.Unlock()
	w.db.Leases.mu.Lock()
	defer w.db.Leases.mu.Unlock()
	for _, task := range s.ready {
		if !w.reachable(task) {
			w.t.Fatalf("no claim will find %+v (I1)", task)
		}
	}
	w.checkLines(s)
	w.checkRooms(s)
	dead, err := w.db.entriesOf(worldCmd, countTenant, domain.QueueStateDLQ).count()
	if err != nil {
		w.t.Fatal(err)
	}
	want := WaitingCount{Ready: int64(len(s.ready)), Delayed: int64(len(s.delayed)), DeadLetters: dead}
	if got := w.db.waiting.of(worldCmd, countTenant); got != want {
		w.t.Fatalf("%+v are counted, the store has %+v", got, want)
	}
}

// reachable is I1: the task has a hint, or it lies where its hint is read from.
func (w *keyWorld) reachable(task worldTask) bool {
	key, h := queueKey(worldCmd, countTenant, task.prio), pendingHint{seq: task.seq, id: task.id}
	if _, queued := w.repo.queued[h]; queued {
		return true
	}
	if o, over := w.repo.overflow[key]; over && task.seq >= o.from {
		return true
	}
	q := w.repo.lines[key]
	if task.key == "" || q == nil || q.lines[task.key] == nil {
		return false
	}
	line := q.lines[task.key]
	_, has := line.hints.find(lineHint{pendingHint: h})
	return has || (line.left != 0 && task.seq >= line.left)
}

// checkLines is I2, I5 and one half of I6. It also requires that a hint with a key
// leads to a ready task: the others would count as parked, and take room in the
// key when their turn comes.
func (w *keyWorld) checkLines(s *worldState) {
	w.t.Helper()
	parked, ready := 0, map[pendingHint]bool{}
	for _, task := range s.ready {
		ready[pendingHint{seq: task.seq, id: task.id}] = true
	}
	for key, q := range w.repo.lines {
		if len(q.lines) == 0 {
			w.t.Fatalf("%s has no lines left and is not forgotten (I6)", key)
		}
		inLines := 0
		for name, line := range q.lines {
			if line.hints.len() == 0 && line.left == 0 {
				w.t.Fatalf("the line of %s is empty and is not forgotten (I6)", name)
			}
			if line.turn == noTurn && !w.getsItsTurn(q, line) {
				w.t.Fatalf("nothing gives the line of %s its turn: %+v (I2)", name, line)
			}
			for _, h := range line.hints.all() {
				if inLines++; !ready[h.pendingHint] {
					w.t.Fatalf("%+v is parked and leads to no task", h)
				}
			}
		}
		if inLines != q.parked {
			w.t.Fatalf("%d hints are parked and %d are counted", inLines, q.parked)
		}
		if hints := inLines + w.repo.queues[key].len(); hints > w.hintCap+len(q.lines) {
			w.t.Fatalf("%d hints with a bound of %d and %d lines (I5)", hints, w.hintCap, len(q.lines))
		}
		parked += inLines
	}
	for key, q := range w.repo.queues {
		if q.len() == 0 || q.len() > w.hintCap {
			w.t.Fatalf("%s has %d hints with a bound of %d (I5)", key, q.len(), w.hintCap)
		}
	}
	if got := w.repo.footprint.parked.Load(); got != int64(parked) {
		w.t.Fatalf("%d hints are parked and the footprint says %d", parked, got)
	}
	for id, k := range w.repo.hintKeys {
		h := pendingHint{seq: k.seq, id: id}
		if _, queued := w.repo.queued[h]; !queued || !ready[h] {
			w.t.Fatalf("%+v has the key %s, but its task or its hint is gone", h, k.name)
		}
	}
}

// getsItsTurn reports whether a line without a turn is where it gets one back.
func (w *keyWorld) getsItsTurn(q *lineQueue, line *keyLine) bool {
	if line.hints.len() == 0 {
		return false
	}
	first := line.hints.all()[0]
	if slices.Contains(w.repo.inflight[first.id].waits, line) {
		return true
	}
	keys := &w.db.Leases.keys
	if slices.Contains(keys.posted, line) {
		return line.atKey && keys.news.Load()
	}
	load := keys.loads[line.ref]
	return line.atKey && load != nil && slices.Contains(load.waiting, line) && load.full(q.policy.limitOf(first.limit), q.policy.ordered)
}

// checkRooms is the other half of I6: the rooms are those of the running tasks
// and of the delayed ones that hold their key.
func (w *keyWorld) checkRooms(s *worldState) {
	w.t.Helper()
	keys := &w.db.Leases.keys
	running, held := map[string]int{}, map[string]int{}
	for _, task := range s.running {
		if task.key != "" {
			running[task.key]++
		}
	}
	for _, task := range s.delayed {
		if task.held {
			held[task.key]++
		}
	}
	tasks := 0
	for ref, load := range keys.loads {
		if load.running != running[ref.name] || load.held != held[ref.name] || load.running+load.held == 0 {
			w.t.Fatalf("%s counts %d running and %d holding tasks, the store has %d and %d (I6)", ref.name, load.running, load.held, running[ref.name], held[ref.name])
		}
		tasks += load.running + load.held
		delete(running, ref.name)
		delete(held, ref.name)
	}
	if len(running)+len(held) != 0 || tasks != len(keys.tasks) {
		w.t.Fatalf("the store has tasks in the keys %v and %v that nobody counts, and %d of %d are known (I6)", running, held, len(keys.tasks), tasks)
	}
	if n := keys.held[refOf(worldCmd, countTenant)]; n != len(slices.DeleteFunc(slices.Clone(s.delayed), func(task worldTask) bool { return !task.held })) {
		w.t.Fatalf("%d tasks hold their key, says the statistic", n)
	}
	places := w.db.Leases.inFlight.usage(refOf(worldCmd, countTenant)).places
	if len(w.db.Leases.m) != len(s.running) || places != len(s.running) {
		w.t.Fatalf("%d tasks run, %d have a lease and %d have a place", len(s.running), len(w.db.Leases.m), places)
	}
}

// ---------- what happens to the queue ----------

func (w *keyWorld) note(format string, args ...any) {
	w.log = append(w.log, fmt.Sprintf(format, args...))
}

func (w *keyWorld) choosePolicy() {
	w.policy = queuetopic.Policy{Dispatch: queuetopic.Dispatch{MaxInFlightPerKey: w.rng.IntN(4), Ordered: w.always || w.rng.IntN(2) == 0}}
	w.book.set(string(worldCmd), w.policy)
	w.note("policy: %d per key, ordered %v", w.policy.MaxInFlightPerKey, w.policy.Ordered)
}

// create makes one task as a rule, and now and then a batch of them.
func (w *keyWorld) create() {
	w.t.Helper()
	if w.rng.IntN(6) > 0 {
		task := w.aNewTask()
		w.note("create %+v", task)
		w.createKeyed(w.t, worldCmd, task)
		return
	}
	tasks := make([]keyedTask, 2+w.rng.IntN(4))
	creates := make([]coretask.Create, len(tasks))
	for i := range tasks {
		tasks[i] = w.aNewTask()
		creates[i] = coretask.Create{
			Context: coretask.WithConcurrency(context.Background(), tasks[i].key, tasks[i].limit), Command: worldCmd, Payload: `{}`,
			Priority: tasks[i].priority, MaxAttempts: 5, TaskID: tasks[i].id, TenantID: countTenant,
		}
		if tasks[i].delay > 0 {
			creates[i].RunAt = w.repo.now().Add(tasks[i].delay)
		}
	}
	w.note("create together %+v", tasks)
	mustCreateAll(w.t, w.repo.EnqueueMany(creates))
}

func (w *keyWorld) aNewTask() keyedTask {
	w.created++
	task := keyedTask{id: fmt.Sprint("t", w.created), key: []string{"", "a", "a", "b", "c", "d"}[w.rng.IntN(6)]}
	if task.key != "" {
		task.limit = max(0, w.rng.IntN(5)-1)
	}
	if !w.always {
		task.priority = []int{0, 0, 3, 9}[w.rng.IntN(4)]
	}
	if w.rng.IntN(4) == 0 {
		task.delay = time.Duration(1+w.rng.IntN(20)) * time.Second
	}
	w.place[task.id] = w.created
	return task
}

// claim compares a claim of up to n tasks with the prediction. A claim starts by
// moving due tasks and ending expired leases, so that is done first and the store
// is read after it.
func (w *keyWorld) claimSome(n int) {
	w.t.Helper()
	ctx := context.Background()
	for {
		moved, err := w.repo.moveDueDelayedForTenant(ctx, worldCmd, 50, countTenant)
		if err != nil {
			w.t.Fatal(err)
		}
		if moved == 0 {
			break
		}
	}
	if _, err := w.repo.requeueExpired(ctx, worldCmd, 50, 3, countTenant); err != nil {
		w.t.Fatal(err)
	}
	s := w.read()
	var got []string
	if n == 1 {
		if id := w.take(w.t, worldCmd); id != "" {
			got = append(got, id)
		}
	} else {
		tasks, err := w.repo.ClaimMany(ctx, countWorker, []domain.Command{worldCmd}, 60, n, 50, 3, countTenant)
		if err != nil {
			w.t.Fatal(err)
		}
		for _, task := range tasks {
			got = append(got, task.ID)
		}
	}
	w.note("claim of %d: %v", n, got)
	for _, id := range got {
		for _, task := range s.startable() {
			if task.id == id || w.late[id] {
				break
			}
			if !w.late[task.id] {
				w.t.Fatalf("a claim of %d took %v, and %s before %+v", n, got, id, task)
			}
		}
		delete(w.late, id)
		if !s.start(id) {
			w.t.Fatalf("a claim of %d took %v, and %s has to wait (I3)", n, got, id)
		}
		w.checkOrder(id)
		w.started[id] = true
	}
	if left := s.startable(); len(got) < n && len(left) > 0 {
		w.t.Fatalf("a claim of %d took %v and left %+v", n, got, left)
	}
}

// checkOrder holds a claim on a queue that is always ordered to the order of the
// creates. The task that was claimed is the first of its key, not counting the
// ones that were created with a delay and are not due yet.
func (w *keyWorld) checkOrder(id string) {
	w.t.Helper()
	key := w.stored(w.t, id).ConcurrencyKey
	if !w.always || key == "" {
		return
	}
	for other, place := range w.place {
		if place >= w.place[id] {
			continue
		}
		task, err := w.repo.Get(context.Background(), other)
		if errors.Is(err, domain.ErrTaskNotFound) || (err == nil && (task.ConcurrencyKey != key || task.Status.Finished())) {
			continue
		}
		if err != nil {
			w.t.Fatal(err)
		}
		if w.started[other] || task.LastKnownLocation != domain.LocationDelayed {
			w.t.Fatalf("%s starts before %s, which was created earlier: %+v (I4)", id, other, task)
		}
	}
}

// pick returns one of the tasks nobody but a worker has in hand, or "".
func (w *keyWorld) pick(from ...[]worldTask) string {
	tasks := slices.DeleteFunc(slices.Concat(from...), func(task worldTask) bool { return w.inHand[task.id] })
	if len(tasks) == 0 {
		return ""
	}
	return tasks[w.rng.IntN(len(tasks))].id
}

// do makes a change to a task and lets it fail: a lease can have run out, or the
// node refuses writes. What became of the task is in the store.
func (w *keyWorld) do(c change, id string) {
	w.t.Helper()
	if id == "" {
		return
	}
	err := c.run(w.changeFixture, changed{id: id, cmd: worldCmd})
	w.note("%s of %s: %v", c.name, id, err)
	if err != nil && !w.leader.refuses.Load() && domain.CodeOf(err) == domain.CodeOf(io.ErrUnexpectedEOF) {
		w.t.Fatalf("%s of %s: %v", c.name, id, err)
	}
}

// refused lets something happen while the node cannot write.
func (w *keyWorld) refused(something func()) {
	w.leader.refuses.Store(true)
	defer w.leader.refuses.Store(false)
	something()
}

func (w *keyWorld) step() {
	w.t.Helper()
	switch op := w.rng.IntN(100); {
	case op < 26:
		w.create()
	case op < 50:
		w.claimSome(1)
	case op < 56:
		w.claimSome(2 + w.rng.IntN(3))
	case op < 76:
		w.endADelivery()
	case op < 88:
		w.administer()
	case op < 92:
		w.skew += time.Duration(1+w.rng.IntN(12)) * time.Second
		w.note("the time is %v", w.skew)
	case op < 94:
		if !w.always {
			w.choosePolicy()
		}
	default:
		w.disturb()
	}
}

// endADelivery ends one, in any of the ways a worker or the server has.
func (w *keyWorld) endADelivery() {
	ends := []change{completeIt, completeIt, completeIt, failIt, nackIt, nackIt, nackLater, nackLater, deferIt, takeBackIt, cancelIt, stopIt, sweepIt}
	id := w.pick(w.read().running)
	end := ends[w.rng.IntN(len(ends))]
	if end.name == sweepIt.name && id != "" {
		w.expireLease(w.t, w.stored(w.t, id))
	}
	w.do(end, id)
}

// administer changes tasks that no worker has.
func (w *keyWorld) administer() {
	w.t.Helper()
	s := w.read()
	switch op := w.rng.IntN(12); {
	case op < 3:
		w.do(cancelIt, w.pick(s.ready, s.delayed))
	case op < 5:
		w.do(deleteIt, w.pick(s.ready, s.delayed))
	case op < 6:
		w.do([]change{purgeReady, purgeDelayed}[w.rng.IntN(2)], "every")
	case op < 9:
		// A dead letter comes back at the end of its line.
		w.do(requeueAll, "every")
		for _, task := range w.read().ready {
			if stored := w.stored(w.t, task.id); w.started[task.id] && stored.Attempts == 0 && stored.Deferrals == 0 {
				w.created++
				w.place[task.id], w.started[task.id] = w.created, false
			}
		}
	default:
		w.passFromHandToHand(s)
	}
}

// passFromHandToHand has an administrator take a parked task in hand, or put one
// down. Tasks without a key are left alone: their hint goes to the end when they
// are put down, which is not what this test is about.
func (w *keyWorld) passFromHandToHand(s *worldState) {
	if len(w.inHand) > 0 {
		id := slices.Min(slices.Collect(maps.Keys(w.inHand)))
		delete(w.inHand, id)
		w.repo.release(id)
		w.note("%s is put down", id)
		return
	}
	keyed := slices.DeleteFunc(s.ready, func(task worldTask) bool { return task.key == "" })
	if id := w.pick(keyed); id != "" && w.repo.tryReserve(id) {
		w.inHand[id] = true
		w.note("%s is taken in hand", id)
	}
}

// disturb makes claims and returns fail, changes the leader or restarts the node.
func (w *keyWorld) disturb() {
	w.t.Helper()
	switch w.rng.IntN(8) {
	case 0, 1, 2:
		for _, task := range w.read().ready {
			w.late[task.id] = task.key == ""
		}
		w.refused(func() {
			var err error
			if w.rng.IntN(2) == 0 {
				_, _, err = w.repo.Claim(context.Background(), countWorker, []domain.Command{worldCmd}, 60, 50, 3, countTenant)
			} else {
				_, err = w.repo.ClaimMany(context.Background(), countWorker, []domain.Command{worldCmd}, 60, 3, 50, 3, countTenant)
			}
			w.note("a claim that cannot write: %v", err)
		})
	case 3, 4:
		w.refused(func() { w.do([]change{nackIt, nackLater, completeIt}[w.rng.IntN(3)], w.pick(w.read().running)) })
	case 5, 6:
		if w.rng.IntN(2) == 0 {
			w.leader.lose(w.t, w.db)
			if ref := refOf(worldCmd, countTenant); w.repo.parkedIn(ref) != 0 || w.db.Leases.heldIn(ref) != 0 {
				w.t.Fatal("a node that does not lead keeps lines or holds")
			}
			w.leader.follower.Store(false)
		}
		w.leader.epoch.Add(1)
		clear(w.late)
		w.note("another term")
	default:
		w.stop()
		w.start()
		w.note("restart")
	}
}

// Whatever happens to its tasks, a queue with concurrency keys delivers what its
// store says it has to.
func TestKeysAgreeWithTheStore(t *testing.T) {
	t.Parallel()
	seeds := uint64(300)
	if testing.Short() {
		seeds = 12
	}
	for seed := range seeds {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			playKeys(t, seed, 250)
		})
	}
}

func playKeys(t *testing.T, seed uint64, steps int) {
	t.Helper()
	w := newKeyWorld(t, seed)
	for range steps {
		w.step()
		w.check()
	}
	w.drain()
}

// drain lets the queue run empty: every task is delivered.
func (w *keyWorld) drain() {
	w.t.Helper()
	for id := range w.inHand {
		w.repo.release(id)
	}
	clear(w.inHand)
	for range 20 * w.created {
		s := w.read()
		if len(s.ready)+len(s.running)+len(s.delayed) == 0 {
			w.claimSome(1) // what is left of the hints goes
			w.expectNoKeys(w.t)
			return
		}
		w.claimSome(3)
		for _, task := range w.read().running {
			w.do(completeIt, task.id)
		}
		w.skew += time.Second
		w.check()
	}
	w.t.Fatalf("the queue does not run empty: %+v", w.read())
}
