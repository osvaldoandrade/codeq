package tasks

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The node that takes a task in, the one that delivers it and the one that gets
// its result can be three different ones. The histograms tell how long the task
// waited and ran all the same, for the tasks of every shard. The nodes share this
// process and with it the histograms, so what is read here is the whole cluster.
func TestDeliveryTimesCoverLeaderChanges(t *testing.T) {
	node.Parallel(t)
	const shards, tasks, command = 2, 6, "timed"
	cluster := suite.NewCluster(t)
	for _, n := range slices.Backward(cluster.Nodes) { // the node that bootstraps goes last
		cluster.Start(n, suite.WithShards(t, shards))
	}
	cluster.WaitFormed()
	// Each node counts what it has seen itself.
	observed := func(name string) (count, sum float64) {
		labels := map[string]string{"command": command}
		for _, n := range cluster.Running() {
			got := n.Metrics(name)
			count, sum = count+got.Total(name+"_count", labels), sum+got.Total(name+"_sum", labels)
		}
		return count, sum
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

	first := cluster.WritableLeader()
	c := suite.NewFinishedClient(t, "").At(first)
	beforeCreates := time.Now()
	for i := range tasks {
		c.Create(fmt.Sprintf("timed-%d", i), command, 5)
	}
	afterCreates := time.Now()

	first.Stop()
	cluster.WritableLeader()
	beforeClaims := time.Now()
	var claimed []string
	wait.Until(t, suite.Patience, "every task to be claimed", func() bool {
		for _, n := range cluster.Running() { // each one delivers the tasks of the shards it leads
			status, raw := c.At(n).Send(http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q],"leaseSeconds":600}`, command))
			var task domain.Task
			if status == http.StatusOK && json.Unmarshal([]byte(raw), &task) == nil {
				claimed = append(claimed, task.ID)
			}
		}
		return len(claimed) >= tasks
	})
	afterClaims := time.Now()
	requireTimes("codeq_task_wait_seconds", waitsBefore, waitedBefore, beforeClaims.Sub(afterCreates), afterClaims.Sub(beforeCreates))

	cluster.Start(first, suite.WithShards(t, shards))
	cluster.WritableLeader().Stop()
	c = c.At(cluster.WritableLeader())
	beforeResults := time.Now()
	for _, id := range claimed {
		c.End(id, "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
	}
	requireTimes("codeq_task_run_seconds", runsBefore, ranBefore, beforeResults.Sub(afterClaims), time.Since(beforeClaims))
}
