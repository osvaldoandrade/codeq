package server

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const retentionGauge = "codeq_retention_behind_seconds"

// Every node has the gauge for each shard from its first scrape on. An alert about a
// series that comes only with the trouble does not tell that it works.
func TestTheRetentionGaugeIsThereFromTheStart(t *testing.T) {
	const shards = 3
	server := startWakeupServerAt(t, t.TempDir(), shards)
	samples := metric.Scrape(t, server.url)
	for shard := range shards {
		series := fmt.Sprintf(`%s{shard="%d"}`, retentionGauge, shard)
		if behind, there := samples[series]; !there || behind != 0 {
			t.Errorf("%s is there: %v, and says %v; want 0", series, there, behind)
		}
	}
}

// stuckRaft leads a shard and takes no write.
type stuckRaft struct{}

func (stuckRaft) IsLeader() bool         { return true }
func (stuckRaft) LeaderHTTPAddr() string { return "" }
func (stuckRaft) Replicate([]byte) error { return domain.ErrLeaderUnavailable }

// The gauge tells which shard is behind: the one that finds a task whose time is over and
// cannot remove it. In the other one the task goes.
func TestTheRetentionGaugeTellsWhichShardIsBehind(t *testing.T) {
	const command, tenant, worker = "retained", "tenant-a", "worker-1"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	rt := &pebbleRuntime{}
	ids := make([]string, 2)
	for shard := range ids {
		db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
		must(err)
		t.Cleanup(func() { _ = db.Close() })
		db.SetFinishedIndex(func() error { return nil })
		db.SetPolicyEnforcement(func() bool { return true })
		// Kept until an hour before it ended.
		db.SetPolicyDefaults(queuetopic.Policy{MaxAttempts: 1, RetentionSeconds: -3600, DLQRetentionSeconds: -3600})
		tasks, err := pebblestore.OpenTaskRepository(db, time.UTC, "fixed", 1, 5)
		must(err)
		task, err := tasks.Enqueue(t.Context(), command, `{}`, 0, "", 1, "", "", "", time.Time{}, tenant)
		must(err)
		_, claimed, err := tasks.Claim(t.Context(), worker, []domain.Command{command}, 60, 50, 1, tenant)
		must(err)
		if !claimed {
			t.Fatal("no task was claimed")
		}
		_, err = pebblestore.NewResultRepository(db, time.UTC).Finish(t.Context(), coretask.Submission{
			WorkerID: worker, TenantID: tenant, Result: domain.ResultRecord{TaskID: task.ID, Status: domain.StatusCompleted},
		})
		must(err)
		ids[shard], rt.dbs = task.ID, append(rt.dbs, db)
	}
	rt.dbs[1].AttachReplicator(stuckRaft{})
	for _, db := range rt.dbs {
		stopped := pebblestore.NewReaper(db, time.UTC, slog.New(slog.DiscardHandler), pebblestore.ReaperOptions{TTLInterval: time.Millisecond}).Start(t.Context())
		t.Cleanup(stopped)
	}

	registry := prometheus.NewRegistry()
	registry.MustRegister(metrics.NewRetentionCollector(rt.retentionBehind))
	behind := func() string {
		families, err := registry.Gather()
		must(err)
		var says []string
		for _, series := range families[0].GetMetric() {
			hours := int(series.GetGauge().GetValue()) / 3600
			says = append(says, fmt.Sprintf("shard %s: %d hours", series.GetLabel()[0].GetValue(), hours))
		}
		return strings.Join(says, ", ")
	}
	gone := func() bool {
		there, err := rt.dbs[0].Has(pebblestore.KeyTask(ids[0]))
		return err == nil && !there
	}
	const want = "shard 0: 0 hours, shard 1: 1 hours"
	if !wait.Poll(wait.DefaultTimeout, func() bool { return gone() && behind() == want }) {
		t.Errorf("the gauge says %q, want %q", behind(), want)
	}
}
