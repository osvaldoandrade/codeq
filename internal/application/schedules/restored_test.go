package schedules

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/restore"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	beforeTheTask = "before the slot has its task"
	betweenThem   = "between the task and the record of the slot"
	afterThem     = "after the record of the slot"
)

// observed calls at around the two writes a slot makes. No other write of the
// runner changes the store, so these are all the states a backup can find.
type observed struct {
	*pebblestore.ScheduleStore
	at func(moment string)
}

func (o observed) Advance(ctx context.Context, id string, step schedule.Step) (schedule.Schedule, bool, error) {
	o.at(betweenThem)
	after, applied, err := o.ScheduleStore.Advance(ctx, id, step)
	o.at(afterThem)
	return after, applied, err
}

type observedTasks struct {
	services.SchedulerService
	at func(moment string)
}

func (o observedTasks) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, attempts int, key, dedupe, id string, runAt time.Time, delay int, tenant string) (*domain.Task, error) {
	o.at(beforeTheTask)
	return o.SchedulerService.CreateTask(ctx, cmd, payload, priority, webhook, attempts, key, dedupe, id, runAt, delay, tenant)
}

// backUp writes a backup of a store with one shard to a file.
func backUp(t *testing.T, db *pebblestore.DB) string {
	t.Helper()
	view := db.Raw().NewSnapshot()
	defer func() { _ = view.Close() }()
	m := archive.Manifest{ClusterID: "old", ClusterVersion: 1, DataFormatVersion: datadir.FormatVersion, Shards: []archive.Shard{{CapturedAt: time.Now()}}}
	var backup bytes.Buffer
	if _, err := archive.Write(&backup, m, func(_ int, w io.Writer) error { return statecopy.Write(w, view) }); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "codeq.tar")
	if err := os.WriteFile(path, backup.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// keepForASecond removes a finished task a second after its end.
func keepForASecond(db *pebblestore.DB) {
	db.SetPolicyDefaults(queuetopic.Policy{MaxAttempts: 5, RetentionSeconds: 1, DLQRetentionSeconds: 1})
	db.SetPolicyEnforcement(func() bool { return true })
	db.SetFinishedIndex(func() error { return nil })
}

// A slot can fire while a backup is taken, so the archive can hold the schedule
// as it was before and the task the slot has made. The restored schedule tries
// the slot again then. It must have one task whatever became of it: a job that
// runs twice is what the key of a slot is there to prevent.
func TestASlotAroundTheCaptureHasOneTask(t *testing.T) {
	const command = domain.Command("SYNC")
	ctx := context.Background()
	db, store, repo, scheduler := openStorage(t, t.TempDir(), time.Now)
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Raw().Set(pebblestore.ClusterKey(), clusterversion.State{ID: "old", Version: 1}.Encode(), nil); err != nil {
		t.Fatal(err)
	}
	putSchedule(t, store, "sync", schedule.Spec{Cron: "* * * * *", Command: string(command)}, runnerStart)
	clk := &clock{t: runnerStart.Add(time.Minute + time.Second)}
	backups := map[string]string{}
	take := func(moment string) { backups[moment] = backUp(t, db) }
	NewRunner(observed{store, take}, observedTasks{scheduler, take}, ParseCron, RunnerOptions{Now: clk.now}).tick(ctx)
	fired, err := store.Get(ctx, "tenant-a", "sync")
	if err != nil || len(fired.RecentRuns) != 1 || len(backups) != 3 {
		t.Fatalf("the slot made %+v, %v and there are the backups %v", fired, err, backups)
	}
	first := fired.LastTaskID
	if _, err := repo.Get(ctx, first); err != nil {
		t.Fatal(err)
	}

	for _, moment := range []string{beforeTheTask, betweenThem, afterThem} {
		for _, meanwhile := range []string{"waits", "is in progress", "has finished", "is gone"} {
			if moment == beforeTheTask && meanwhile != "waits" {
				continue // there is no task yet
			}
			t.Run(moment+" and the task "+meanwhile, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "restored")
				_, err := restore.Run(ctx, restore.Options{From: backups[moment], DataDir: dir, Versions: clusterversion.Range{Min: 1, Max: 1}, Sizes: pebblestore.Options{MemTableBytes: 1 << 20}})
				if err != nil {
					t.Fatal(err)
				}
				db, store, repo, scheduler := openStorage(t, dir, time.Now, keepForASecond)
				defer func() { _ = db.Close() }()
				bring(t, db, scheduler, repo, command, meanwhile, first)
				tick := func(minute int) schedule.Schedule {
					t.Helper()
					clk := &clock{t: runnerStart.Add(time.Duration(minute)*time.Minute + time.Second)}
					NewRunner(store, scheduler, ParseCron, RunnerOptions{Now: clk.now}).tick(ctx)
					got, err := store.Get(ctx, "tenant-a", "sync")
					if err != nil {
						t.Fatal(err)
					}
					return got
				}

				got := tick(1)
				if h := history(got); h != "10:01 fired" {
					t.Errorf("the history is %q", h)
				}
				if again := got.LastTaskID != first; again != (moment == beforeTheTask) {
					t.Errorf("the slot has the task %s, and the archive was written with %s", got.LastTaskID, first)
				}
				stats, err := repo.QueueStats(ctx, command, "tenant-a")
				if waiting := stats.Ready == 1; err != nil || stats.Ready > 1 || waiting != (meanwhile == "waits") {
					t.Errorf("the queue has %+v, %v", stats, err)
				}

				// The schedule goes on with the next slot.
				got = tick(2)
				if h := history(got); h != "10:02 fired, 10:01 fired" || got.LastTaskID == first {
					t.Errorf("a minute later the history is %q and the last task %s", h, got.LastTaskID)
				}
				if after, err := repo.QueueStats(ctx, command, "tenant-a"); err != nil || after.Ready != stats.Ready+1 {
					t.Errorf("a minute later the queue has %+v, %v", after, err)
				}
			})
		}
	}
}

// bring brings the task that the archive holds into a state it can be in when
// the restored schedule comes to its slot.
func bring(t *testing.T, db *pebblestore.DB, scheduler services.SchedulerService, repo *pebblestore.TaskRepository, command domain.Command, meanwhile, id string) {
	t.Helper()
	if meanwhile == "waits" {
		return
	}
	ctx := context.Background()
	task, ok, err := scheduler.ClaimTask(ctx, "worker", []domain.Command{command}, 60, 0, "tenant-a")
	if err != nil || !ok || task.ID != id {
		t.Fatalf("claimed %+v, %v; want the task %s of the archive", task, err, id)
	}
	if meanwhile == "is in progress" {
		return
	}
	_, err = pebblestore.NewResultRepository(db, time.UTC).Finish(ctx, coretask.Submission{WorkerID: "worker", TenantID: "tenant-a", Result: domain.ResultRecord{
		TaskID: id, Status: domain.StatusCompleted, Result: map[string]any{"ok": true}, CompletedAt: time.Now(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if meanwhile == "has finished" {
		return
	}
	sweeping, stop := context.WithCancel(ctx)
	ended := pebblestore.NewReaper(db, time.UTC, nil, pebblestore.ReaperOptions{TTLInterval: 20 * time.Millisecond}).Start(sweeping)
	defer ended()
	defer stop()
	wait.Until(t, wait.DefaultTimeout, "the retention of the task to end", func() bool {
		_, err := repo.Get(ctx, id)
		return errors.Is(err, domain.ErrTaskNotFound)
	})
}
