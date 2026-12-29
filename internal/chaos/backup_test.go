//go:build chaos && unix

package chaos

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

const (
	pathBackup = "/v1/codeq/admin/cluster/backup"
	// backupTimeout bounds the download of a backup. Its client gives up sooner
	// when no answer begins (requestTimeout).
	backupTimeout = 30 * time.Second
	// slowChunk is what a slow client takes of a backup before it rests for
	// slowRest.
	slowChunk = 64 << 10
	slowRest  = 5 * time.Millisecond

	// Nobody works on the tasks of commandBallast. They have so much in them that
	// a backup takes a slow client more than a second.
	commandBallast = "chaos-ballast"
	ballastTasks   = 24
	ballastBytes   = 640 << 10
)

// addBallast creates the tasks of commandBallast before the first fault.
func (s *scenario) addBallast() bool {
	payload := strings.Repeat("x", ballastBytes)
	for n := range ballastTasks {
		body := map[string]any{"command": commandBallast, "taskId": fmt.Sprintf("ballast-%d", n), "payload": payload}
		if got := s.api.send(s.cluster.ids[0], http.MethodPost, "/v1/codeq/tasks", producerToken, body, requestTimeout); got.outcome() != Ack {
			s.problem("no fault was injected yet, and a create was answered with %d %s", got.status, got.reason())
			return false
		}
	}
	return true
}

// checkBallast requires every node to have the tasks of commandBallast.
func (s *scenario) checkBallast() {
	for _, node := range s.cluster.ids {
		if q, err := s.api.QueueStats(node, commandBallast); err != nil || q != (QueueStats{Ready: ballastTasks}) {
			s.problem("%s counts %+v (%v) for %s, want %d tasks that wait", node, q, err, commandBallast, ballastTasks)
		}
	}
}

// errNoAnswer is why a client gives up a request for a backup.
var errNoAnswer = fmt.Errorf("no answer within %s", requestTimeout)

// backup is a backup that has arrived whole.
type backup struct {
	path, node string
	size       int64
	// asked is when the request was sent and begun when its answer began.
	asked, begun time.Time
}

// Backup asks a node for a backup, writes it to a file and checks it.
func (a *api) Backup(node, path string, slowly bool) (*backup, error) {
	a.env.throttle()
	ctx, cancel := context.WithTimeout(context.Background(), backupTimeout)
	defer cancel()
	ctx, giveUp := context.WithCancelCause(ctx)
	defer giveUp(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cluster.nodes[node].url()+pathBackup, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+producerToken)
	patience := time.AfterFunc(requestTimeout, func() { giveUp(errNoAnswer) })
	defer patience.Stop()
	b := &backup{path: path, node: node, asked: time.Now()}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, cmp.Or(context.Cause(ctx), err)
	}
	defer func() { _ = resp.Body.Close() }()
	b.begun = time.Now()
	patience.Stop()
	if resp.StatusCode != http.StatusOK {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, answer{status: resp.StatusCode, body: raw, err: err}.reason())
	}
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	var from io.Reader = resp.Body
	if slowly {
		from = slowReader{from}
	}
	_, err = archive.Verify(ctx, io.TeeReader(from, file))
	info, statErr := file.Stat()
	if err := errors.Join(err, statErr, file.Close()); err != nil {
		return nil, errors.Join(err, os.Remove(path))
	}
	b.size = info.Size()
	return b, nil
}

// slowReader is a client that takes its time.
type slowReader struct{ from io.Reader }

func (r slowReader) Read(p []byte) (int, error) {
	time.Sleep(slowRest)
	return r.from.Read(p[:min(len(p), slowChunk)])
}

// lacks returns the tasks that are not in the backup although their create was
// acknowledged before somebody asked for it.
func (b *backup) lacks(ops []Op) ([]string, error) {
	file, err := os.Open(b.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	keys := map[string]bool{}
	_, err = archive.Read(context.Background(), file, func(_ int, entries statestream.Entries) error {
		for {
			key, _, err := entries.Next()
			if err != nil {
				return ignoreEOF(err)
			}
			keys[string(key)] = true
		}
	})
	var missing []string
	for i := range ops {
		if op := &ops[i]; op.Kind == KindCreate && op.Outcome == Ack && op.End.Before(b.asked) && !keys[string(pebblestore.KeyTask(op.Task.ID))] {
			missing = append(missing, op.Task.ID)
		}
	}
	return missing, err
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// Lose kills every node at the same time and leaves nothing on their disks.
func (c *Cluster) Lose() error {
	c.mark("lose every node")
	exits := map[string]<-chan struct{}{}
	for _, id := range c.ids {
		if exited, err := c.nodes[id].signal(syscall.SIGKILL, true); err == nil {
			exits[id] = exited
		}
	}
	var failed error
	for id, exited := range exits {
		failed = errors.Join(failed, waitExit(id, exited))
	}
	for _, id := range c.ids {
		failed = errors.Join(failed, os.RemoveAll(c.nodes[id].data()))
	}
	return failed
}

// Restore makes a new cluster from a backup, as docs/recovery.md says: the command
// writes the data directory of one node, and that node forms the cluster. env is added
// to its environment.
func (c *Cluster) Restore(id, from string, env ...string) error {
	n := c.nodes[id]
	n.mark("restore %s", from)
	cmd := exec.Command(n.binary, "restore", "--from", from, "--data-dir", n.data())
	cmd.Stdout, cmd.Stderr = n.log, n.log
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("restore on %s: %w\n%s", id, err, c.LogTail(id, 20))
	}
	n.env = append(append(n.env, "RAFT_BOOTSTRAP=true"), env...)
	c.ids = []string{id}
	return c.Restart(id)
}

// leaderFault takes the leader away for a time. The other two go on without it.
type leaderFault struct {
	name, undo string
	do, end    func(c *Cluster, leader string) error
	// sending says that the leader is sending a backup when the fault comes.
	// Otherwise it is asked for one once the others have gone on without it: it
	// must not send what it has.
	sending bool
}

var leaderFaults = []leaderFault{
	{name: "partition", undo: "heal", do: func(c *Cluster, leader string) error {
		c.Partition([]string{leader}, c.Others(leader))
		return nil
	}, end: func(c *Cluster, _ string) error { c.Heal(); return nil }},
	{name: "kill", undo: "restart", do: (*Cluster).Kill, end: (*Cluster).Restart, sending: true},
	{name: "stop", undo: "restart", do: (*Cluster).Stop, end: (*Cluster).Restart, sending: true},
}

// backupsDuringAFault takes the leader away and has the others send a backup before
// it is back, which it returns. The leader is asked for one too, before the fault or
// during it.
func (s *scenario) backupsDuringAFault(round int) *backup {
	leader := s.leader()
	if leader == "" {
		return nil
	}
	fault, another := leaderFaults[round%len(leaderFaults)], filepath.Join(s.dir, "another.tar")
	var awaitOther func() *backup
	if fault.sending {
		// A follower that is asked passes on what the leader sends.
		awaitOther = s.requestBackup([]string{s.pick(s.cluster.ids)}, another, true, 0)
		s.dwell(100*time.Millisecond, 700*time.Millisecond)
	}
	if !s.inject(fault.name, leader, true, func() error { return fault.do(s.cluster, leader) }) {
		return nil
	}
	awaitTaken := s.requestBackup(s.cluster.Others(leader), filepath.Join(s.dir, fmt.Sprintf("backup-%d.tar", round%2)), false, leaderTimeout)
	settled, taken := s.settle(fault.name+" "+leader), awaitTaken()
	if taken == nil {
		s.problem("no node has sent a whole backup within %s of %s %s", leaderTimeout, fault.name, leader)
	}
	if taken == nil || !settled {
		return nil
	}
	if !fault.sending {
		awaitOther = s.requestBackup([]string{leader}, another, false, 0)
	}
	s.dwell(500*time.Millisecond, 1500*time.Millisecond)
	if !s.inject(fault.undo, leader, true, func() error { return fault.end(s.cluster, leader) }) || !s.settle(fault.undo+" "+leader) {
		return nil
	}
	awaitOther()
	return taken
}

// requestBackup asks the given nodes for a backup, one after the other until one of
// them has sent it whole or the time is over, but at least once. The function it
// returns waits for that and checks everything that has arrived. It returns nil when
// that was no whole backup.
func (s *scenario) requestBackup(nodes []string, path string, slowly bool, patience time.Duration) (await func() *backup) {
	var b *backup
	var failures []error
	ended, client := make(chan struct{}), s.api.session()
	go func() {
		defer close(ended)
		defer client.close()
		for n, started := 0, time.Now(); b == nil && (n == 0 || time.Since(started) < patience); n++ {
			node := nodes[n%len(nodes)]
			var err error
			if b, err = client.Backup(node, path, slowly); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", node, err))
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	return func() *backup {
		<-ended
		for _, err := range failures {
			s.requireCut(err)
		}
		if b != nil {
			s.t.Logf("%s sent a whole backup of %d KiB, asked for at %s", b.node, b.size>>10, stamp(b.asked))
			s.requireAcknowledged(b)
		}
		return b
	}
}

// requireCut requires a backup that did not arrive whole to have been refused or cut
// off. No fault may change what arrives.
func (s *scenario) requireCut(err error) {
	s.t.Logf("no backup of %v", err)
	if damaged := (*archive.DamagedError)(nil); errors.As(err, &damaged) {
		s.problem("a backup arrived damaged: %v", err)
	}
}

// requireAcknowledged requires a whole backup to have every task that was
// acknowledged before.
func (s *scenario) requireAcknowledged(b *backup) {
	missing, err := b.lacks(s.history.Ops())
	if err != nil {
		s.problem("read the backup of %s: %v", b.node, err)
	}
	if len(missing) > 0 {
		s.problem("the backup that %s sent at %s lacks %d tasks that were acknowledged before, for example %s", b.node, stamp(b.begun), len(missing), missing[0])
	}
}

// goOnFrom loses the cluster a few seconds after a backup, goes on with it on one
// node, and gives it its other nodes back.
func (s *scenario) goOnFrom(b *backup) bool {
	members := s.cluster.ids
	node := s.loseAndRestore(b)
	return node != "" && s.killAndRestart(node) && s.growAgain(node, slices.DeleteFunc(slices.Clone(members), func(id string) bool { return id == node }))
}

// loseAndRestore ends every node for good a few seconds after a backup, restores the
// cluster from it on one of them, and has the producers send again what they know to
// be lost. env is added to the environment of that node, which is returned, or "".
func (s *scenario) loseAndRestore(b *backup, env ...string) string {
	s.dwell(2*time.Second, 4*time.Second)
	if !s.inject("lose-every-node", "", false, s.cluster.Lose) {
		return ""
	}
	// A callback that a node had sent before it was gone may not have been read yet.
	s.dwell(200*time.Millisecond, 400*time.Millisecond)
	s.loss = &Loss{Asked: b.asked, Begun: b.begun, Ended: time.Now()}
	node := s.pick(s.cluster.ids)
	if !s.inject("restore", node, true, func() error { return s.cluster.Restore(node, b.path, env...) }) || !s.settle("restore "+node) {
		return ""
	}
	if _, refused, err := s.api.CallbacksOwed(node); refused || err != nil {
		// The backup is from a time when the cluster did not keep its callbacks yet.
		s.work.callbacks.Store(&outbox{ask: []string{node}})
	}
	s.createAgain()
	s.dwell(1*time.Second, 2*time.Second)
	return node
}

// killAndRestart kills the only node there is. What it has is in a log of its own, and
// it goes on from there.
func (s *scenario) killAndRestart(node string) bool {
	return s.inject("kill", node, false, func() error { return s.cluster.Kill(node) }) &&
		s.inject("restart", node, true, func() error { return s.cluster.Restart(node) }) && s.settle("restart "+node)
}

// growAgain adds the other nodes to the restored one, with empty disks. Then that one
// is killed, and the others have to go on with what they got from it.
func (s *scenario) growAgain(restored string, others []string) bool {
	for _, node := range others {
		if !s.inject("start-empty", node, true, func() error { return s.cluster.StartEmpty(node) }) ||
			!s.inject("add", node, true, func() error { return s.api.AddMember(node, slices.Clone(s.cluster.ids)) }) || !s.settle("add "+node) {
			return false
		}
		s.cluster.ids = append(s.cluster.ids, node)
	}
	slices.Sort(s.cluster.ids)
	if !s.expectEveryNodeToVote() || !s.inject("kill", restored, true, func() error { return s.cluster.Kill(restored) }) || !s.settle("kill "+restored) {
		return false
	}
	s.dwell(1*time.Second, 2*time.Second)
	return s.inject("restart", restored, true, func() error { return s.cluster.Restart(restored) }) && s.settle("restart "+restored)
}

// createAgain repeats every create that names its task and that the lost cluster
// had acknowledged since shortly before the backup. A task that is in the backup has
// to be the answer, and the others are made anew.
func (s *scenario) createAgain() {
	const before = 2 * time.Second
	sent := map[string]bool{}
	for _, op := range s.history.Ops() {
		if op.Kind != KindCreate || op.Outcome != Ack || (op.TaskID == "" && op.IdemKey == "") || sent[op.Logical] ||
			op.Start.Before(s.loss.Asked.Add(-before)) || op.End.After(s.loss.Ended) {
			continue
		}
		sent[op.Logical] = true
		// The whole request: with another concurrency key the same idempotency key
		// names another task.
		spec := createSpec{
			Logical: op.Logical, Command: op.Command, TaskID: op.TaskID, IdemKey: op.IdemKey,
			Key: op.Task.ConcurrencyKey, KeyLimit: op.Task.ConcurrencyLimit,
		}
		if again := s.api.Create("producer-again", s.cluster.ids[0], spec); again.Outcome != Ack {
			s.problem("create %s was sent again after the restore and answered with %d %s", op.Logical, again.Status, again.Error)
			return
		}
	}
	s.t.Logf("%d creates were sent again after the restore", len(sent))
}

// checkLoss requires a restored cluster to have no task that was created after the
// backup, unless its create was sent again. It also requires the run to have lost
// some, because otherwise the restore was no different from a restart.
func (s *scenario) checkLoss(ops []Op, final FinalState) {
	again := map[string]bool{}
	for i := range ops {
		if op := &ops[i]; op.Kind == KindCreate && op.End.After(s.loss.Ended) {
			again[op.Logical] = true
		}
	}
	lost := map[string]bool{}
	for i := range ops {
		op := &ops[i]
		if op.Kind != KindCreate || op.Outcome != Ack || !s.loss.Has(op) || !op.Task.CreatedAt.After(s.loss.Begun) {
			continue
		}
		lost[op.Task.ID] = true
		if _, there := final.view(op.Task.ID); there && !again[op.Logical] {
			s.problem("task %s was created at %s and is there after the restore of a backup that was taken before %s", op.Task.ID, stamp(op.Task.CreatedAt), stamp(s.loss.Begun))
		}
	}
	kept := slices.DeleteFunc(slices.Clone(ops), func(op Op) bool { return s.loss.Has(&op) })
	s.t.Logf("the restore took away %d operations, among them the creates of %d tasks", len(ops)-len(kept), len(lost))
	if len(lost) == 0 {
		s.problem("no task was created between the backup and the end of the cluster")
	}
	s.checkBallast()
}
