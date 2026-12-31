package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The node that takes a task in, the one that delivers it and the one that gets
// its result can be three different ones. The histograms tell how long the task
// waited and ran all the same, for the tasks of every shard. The nodes share this
// process and with it the histograms, so what is read here is the whole cluster.
func TestDeliveryTimesCoverLeaderChanges(t *testing.T) {
	parallelCluster(t)
	const shards, tasks, command = 2, 6, "timed"
	cluster := newVersionCluster(t)
	for _, n := range slices.Backward(cluster.nodes) { // the node that bootstraps goes last
		cluster.start(n, withShards(t, shards))
	}
	cluster.waitFormed()
	// The histograms also have what this test observed when it ran before in this
	// process, so it looks at what it adds to them.
	observed := func(name string) (count, sum float64) {
		got, labels := metric.Process(t, name), map[string]string{"command": command}
		return got.Total(name+"_count", labels), got.Total(name+"_sum", labels)
	}
	waitsBefore, waitedBefore := observed("codeq_task_wait_seconds")
	runsBefore, ranBefore := observed("codeq_task_run_seconds")
	// The tasks took between least and most each.
	requireTimes := func(name string, countBefore, sumBefore float64, least, most time.Duration) {
		t.Helper()
		count, sum := observed(name)
		count, sum = count-countBefore, sum-sumBefore
		if count != tasks || sum < tasks*least.Seconds() || sum > tasks*most.Seconds() {
			t.Errorf("%s has %v observations of %vs together; want %d between %v and %v", name, count, sum, tasks, least, most)
		}
	}

	first := cluster.leader()
	c := newFinishedClient(t, "").at(first)
	beforeCreates := time.Now()
	for i := range tasks {
		c.create(fmt.Sprintf("timed-%d", i), command, 5)
	}
	afterCreates := time.Now()

	first.stop()
	cluster.leader()
	beforeClaims := time.Now()
	var claimed []string
	wait.Until(t, 20*time.Second, "every task to be claimed", func() bool {
		for _, n := range cluster.running() { // each one delivers the tasks of the shards it leads
			status, raw := c.at(n).send(http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q],"leaseSeconds":600}`, command))
			var task domain.Task
			if status == http.StatusOK && json.Unmarshal([]byte(raw), &task) == nil {
				claimed = append(claimed, task.ID)
			}
		}
		return len(claimed) >= tasks
	})
	afterClaims := time.Now()
	requireTimes("codeq_task_wait_seconds", waitsBefore, waitedBefore, beforeClaims.Sub(afterCreates), afterClaims.Sub(beforeCreates))

	cluster.start(first, withShards(t, shards))
	cluster.leader().stop()
	c = c.at(cluster.leader())
	beforeResults := time.Now()
	for _, id := range claimed {
		c.end(id, "result", completedBody)
	}
	requireTimes("codeq_task_run_seconds", runsBefore, ranBefore, beforeResults.Sub(afterClaims), time.Since(beforeClaims))
}
