//go:build chaos && unix

package chaos

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/storage/diskguard"
)

// A node keeps its queue on a volume, and a volume fills: with the queue, or with
// what else is on it. The server guards against it (docs/storage-safety.md). At
// 80% it takes no new task, and everything that empties the queue goes on. It
// holds a reserve that it gives up when the volume is full, so that it can still
// write what it has to.
//
// The scenarios here give each node a small volume to itself and fill it with a
// file beside the data directory, as a log or another program would.

const (
	// maxVolume is the largest volume the harness is willing to fill. The
	// directories of -chaos.volumes are filled to the brim, and a mistake
	// there should not cost a developer the disk.
	maxVolume = 1 << 30
	// fillerName is the file that fills a volume.
	fillerName = "filler"
	// reserveName is the reserve of the server in its data directory.
	reserveName = "codeq-reserve.ballast"
	// closeTimeout bounds how long the guard may take to notice a volume that
	// was filled. It samples once a second here.
	closeTimeout = 10 * time.Second
	// brim asks Fill for all the volume takes.
	brim = 1.0
	// noSpace is what a process is told that writes to a full volume.
	noSpace = "no space left on device"
)

// guarded are the settings of a node whose volume the harness fills: the guard
// as it is shipped, a look at the volume every second instead of every five, and
// a memtable that a small volume can hold several times over.
var guarded = []string{
	"STORAGE_ADMISSION_MAX_USED_FRACTION=0.8",
	"STORAGE_RESERVE_BYTES=67108864",
	"STORAGE_CHECK_INTERVAL_SECONDS=1",
	"PEBBLE_MEMTABLE_BYTES=4194304",
}

// smallVolumes returns the volumes of -chaos.volumes, one for each node, and
// skips the scenario when there are none.
func smallVolumes(t *testing.T) []string {
	t.Helper()
	if *flagVolumes == "" {
		t.Skip("the scenario fills the volume of a node, so each node needs a small one to itself: -chaos.volumes (docs/resilience.md)")
	}
	volumes := strings.Split(*flagVolumes, ",")
	if len(volumes) != 3 {
		t.Fatalf("-chaos.volumes names %d directories, want one for each of the three nodes", len(volumes))
	}
	for i, dir := range volumes {
		abs, err := filepath.Abs(dir)
		if err == nil {
			err = checkVolume(abs)
		}
		if err != nil {
			t.Fatalf("-chaos.volumes: %v", err)
		}
		volumes[i] = abs
	}
	return volumes
}

// checkVolume refuses a directory that is not the mount point of a small volume.
func checkVolume(dir string) error {
	here, err := status(dir)
	if err != nil {
		return err
	}
	above, err := status(filepath.Dir(dir))
	if err != nil {
		return err
	}
	if here.Dev == above.Dev {
		return fmt.Errorf("%s is a directory of the volume around it; the scenario fills it, so it has to be a volume of its own", dir)
	}
	volume, err := diskguard.Statfs(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	if volume.TotalBytes > maxVolume {
		return fmt.Errorf("%s holds %d MiB; the scenario fills it, so it takes at most %d MiB", dir, volume.TotalBytes>>20, maxVolume>>20)
	}
	return nil
}

// status returns what the system knows of a directory, with the device it is on.
func status(dir string) (*syscall.Stat_t, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("%s: the device of the directory is not known", dir)
	}
	return stat, nil
}

// emptyVolume removes what a scenario has left on a volume.
func emptyVolume(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// Fill writes to the volume of a node, beside its data directory, until the
// given fraction of the volume is in use, or with brim until the volume takes no
// more. It returns the fraction that is in use afterwards, as the server
// measures it.
func (c *Cluster) Fill(id string, fraction float64) (float64, error) {
	n := c.nodes[id]
	before, err := diskguard.Statfs(n.volume)
	if err != nil {
		return 0, err
	}
	aim := uint64(float64(before.TotalBytes) * fraction)
	want := aim - min(before.UsedBytes(), aim)
	if fraction >= brim {
		want = before.TotalBytes // more than there is: the volume ends the writing
	}
	n.mark("fill the volume to %.0f%%", fraction*100)
	f, err := os.OpenFile(filepath.Join(n.volume, fillerName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	// Not zeroes, which a file system may leave out.
	chunk := []byte(strings.Repeat("codeq chaos filler\n", 3450))
	for written := uint64(0); written < want; {
		wrote, err := f.Write(chunk[:min(uint64(len(chunk)), want-written)])
		written += uint64(wrote)
		switch {
		case err == nil:
		case !errors.Is(err, syscall.ENOSPC):
			return 0, err
		case fraction < brim:
			return 0, fmt.Errorf("the volume of %s was full %d bytes before it was to be %.0f%% full: %w", id, want-written, fraction*100, err)
		case len(chunk) > 512:
			chunk = chunk[:512] // the last blocks
		default:
			want = written
		}
	}
	_ = f.Sync()
	after, err := diskguard.Statfs(n.volume)
	return after.UsedFraction(), err
}

// Free removes what Fill wrote to the volume of a node.
func (c *Cluster) Free(id string) error {
	n := c.nodes[id]
	if n.volume == "" {
		return nil
	}
	err := os.Remove(filepath.Join(n.volume, fillerName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	n.mark("free the volume")
	return err
}

// FreeAll removes what Fill wrote to any volume.
func (c *Cluster) FreeAll() error {
	var errs []error
	for _, id := range c.ids {
		errs = append(errs, c.Free(id))
	}
	return errors.Join(errs...)
}

// outgrown names the nodes whose volume is above the threshold of the guard with
// what the node itself has written, while the harness has no file on any volume.
// A leader among them refuses new tasks, as it should, and the run then says
// nothing about the server: the volumes are too small for a run of this length.
// A node with three shards has written about 100 MiB after ten minutes.
func (c *Cluster) outgrown() []string {
	var full []string
	for _, id := range c.ids {
		n := c.nodes[id]
		if n.volume == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(n.volume, fillerName)); err == nil {
			return nil
		}
		// The guard closes a little below its threshold when the next snapshot
		// would not fit beside the last one.
		if volume, err := diskguard.Statfs(n.volume); err == nil && volume.UsedFraction() >= 0.75 {
			full = append(full, fmt.Sprintf("%s (%.0f%% of %d MiB)", id, volume.UsedFraction()*100, volume.TotalBytes>>20))
		}
	}
	return full
}

// MayEnd says whether a node may end its process by itself from now on. A node
// that can write nothing any more does: its log does not recover from a write
// that failed.
func (c *Cluster) MayEnd(id string, may bool) {
	n := c.nodes[id]
	n.mu.Lock()
	defer n.mu.Unlock()
	n.mayEnd = may
}

// The volumes of the nodes fill up, one at a time and two together, above the
// threshold of the guard and to the brim. The leader decides with its own volume
// whether the cluster takes a new task, so it is always among them.
//
// Above the threshold the cluster refuses creates with storage_capacity, and what
// empties the queue goes on. To the brim, the node gives up its reserve and goes
// on with that, or its process ends at the first write that fails; then it has to
// start again on the volume as it is, because the reserve is still there to give
// up. When there is room again, the cluster takes tasks again without anybody's
// help. Nothing that was acknowledged may be lost on the way.
func TestChaos_FullDisk(t *testing.T) {
	volumes := smallVolumes(t)
	runPlan(t, plan{cluster: clusterSpec{volumes: volumes, env: guarded}, schedules: scheduleCommands, ordered: true, fanout: true, nemesis: func(s *scenario) {
		for round := 0; s.running(); round++ {
			leader := s.leader()
			if leader == "" {
				return
			}
			var ok bool
			switch round % 3 {
			case 0:
				ok = s.fillAboveTheThreshold(leader)
			case 1:
				ok = s.fillToTheBrim(leader)
			default:
				ok = s.fillAboveTheThreshold(leader, s.pick(s.cluster.Others(leader)))
			}
			if !ok {
				return
			}
			s.dwell(500*time.Millisecond, 1500*time.Millisecond)
		}
	}})
}

// fillAboveTheThreshold fills the volumes of the given nodes, the leader first,
// to nine tenths, waits until the cluster refuses new tasks for it, and makes
// room again. Meanwhile the tasks that were there have to go on to their end.
func (s *scenario) fillAboveTheThreshold(nodes ...string) bool {
	s.stock()
	target := strings.Join(nodes, ",")
	var closed time.Time
	if !s.inject("fill", target, false, func() error {
		for _, id := range nodes {
			if used, err := s.cluster.Fill(id, 0.9); err != nil {
				return err
			} else if used < 0.85 {
				return fmt.Errorf("the volume of %s is %.0f%% full after it was filled", id, used*100)
			}
		}
		var err error
		closed, err = s.awaitRefusal(nodes)
		return err
	}) {
		return false
	}
	if !closed.IsZero() && !s.awaitDrainSince(closed) {
		return false
	}
	s.dwell(500*time.Millisecond, 1500*time.Millisecond)
	return s.inject("free", target, true, func() error { return s.cluster.FreeAll() }) && s.settle("free "+target)
}

// stockDelay is how long nobody may claim a stocked task: longer than the guard
// takes to close.
const stockDelay = 5

// stock creates tasks that nobody may claim for some seconds: when the guard
// has closed, there is something left to hand out.
func (s *scenario) stock() {
	for n := range 12 {
		spec := createSpec{Logical: fmt.Sprintf("stock-%d-%d", s.faults, n), Command: commandMain, DelaySeconds: stockDelay}
		spec.TaskID = "t-" + spec.Logical
		s.api.Create("nemesis", s.cluster.ids[n%len(s.cluster.ids)], spec)
	}
}

// awaitRefusal waits until the node that leads refuses a create because its
// volume is full, and returns when it did. When a node with room has come to
// lead instead, the cluster takes new tasks, as it should, and the time is zero.
func (s *scenario) awaitRefusal(full []string) (time.Time, error) {
	last := "no answer"
	for n, deadline := 0, time.Now().Add(closeTimeout); time.Now().Before(deadline); n++ {
		for _, id := range s.cluster.leaders(s.cluster.ids) {
			if !slices.Contains(full, id) {
				s.t.Logf("%s leads now, whose volume has room: the cluster takes new tasks", id)
				return time.Time{}, nil
			}
			op := s.api.Create("nemesis", id, createSpec{Logical: fmt.Sprintf("refusal-%d-%d", s.faults, n), Command: commandMain, Timeout: probeTimeout})
			if op.Status == 429 && op.Error == storageCapacity {
				return op.End, nil
			}
			last = fmt.Sprintf("%d %s from %s", op.Status, op.Error, id)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return time.Time{}, fmt.Errorf("no leader refused a create with %s within %s of a volume that is nine tenths full; the last answer: %s", storageCapacity, closeTimeout, last)
}

// awaitDrainSince requires that workers got tasks and ended them after the
// guard had closed: the stocked ones became ready then.
func (s *scenario) awaitDrainSince(closed time.Time) bool {
	claims, results := 0, 0
	for deadline := closed.Add(stockDelay*time.Second + *flagRecovery); ; time.Sleep(200 * time.Millisecond) {
		claims, results = 0, 0
		for _, op := range s.history.Ops() {
			if op.Outcome != Ack || op.Start.Before(closed) {
				continue
			}
			switch {
			case op.Kind == KindClaim && op.Task != nil:
				claims++
			case op.Kind == KindResult:
				results++
			}
		}
		if claims > 0 && results > 0 {
			s.t.Logf("while the cluster refused new tasks, %d claims and %d results were acknowledged", claims, results)
			return true
		}
		if time.Now().After(deadline) {
			break
		}
	}
	s.problem("while the cluster refused new tasks, %d claims and %d results were acknowledged in %s; a full volume must not stop what empties the queue",
		claims, results, time.Since(closed).Round(time.Second))
	return false
}

// fillToTheBrim fills the volume of the leader until it takes no more. The node
// goes on with its reserve, or its process ends. Then it has to start again
// while the volume is still as full, if the reserve was still there to be given
// up. With room again, the cluster takes tasks.
func (s *scenario) fillToTheBrim(node string) bool {
	s.cluster.MayEnd(node, true)
	defer s.cluster.MayEnd(node, false)
	if !s.inject("fill-up", node, false, func() error {
		_, err := s.cluster.Fill(node, brim)
		return err
	}) {
		return false
	}
	s.dwell(2*time.Second, 4*time.Second)
	n := s.cluster.nodes[node]
	if n.running() {
		s.t.Logf("%s goes on with a volume that was filled to the brim", node)
	} else if !s.restartOnAFullVolume(node) {
		return false
	}
	if !s.inject("free", node, true, func() error { return s.cluster.Free(node) }) {
		return false
	}
	if !n.running() {
		// It did not start on the full volume, for want of a reserve.
		if !s.inject("restart", node, true, func() error { return s.cluster.Restart(node) }) {
			return false
		}
	}
	return s.settle("free " + node)
}

// restartOnAFullVolume starts a node whose process ended on a full volume, with
// the volume as it is. It reports false when something is wrong.
func (s *scenario) restartOnAFullVolume(node string) bool {
	n := s.cluster.nodes[node]
	if tail := s.cluster.LogTail(node, 60); !strings.Contains(tail, noSpace) {
		s.problem("%s ended while its volume was full, and its log does not say that this is why\n%s", node, tail)
		return false
	}
	_, err := os.Stat(filepath.Join(n.data(), reserveName))
	reserve := err == nil
	s.t.Logf("%s ended at a write that its full volume refused; its reserve is there: %t", node, reserve)
	if !reserve {
		// Without the reserve it can open its store only once there is room.
		return true
	}
	return s.inject("restart", node, false, func() error { return s.cluster.Restart(node) })
}
