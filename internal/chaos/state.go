package chaos

// QueueStats are the counters a node reports for one command, and whether its
// queue is paused.
type QueueStats struct {
	Ready      int64 `json:"ready"`
	Delayed    int64 `json:"delayed"`
	InProgress int64 `json:"inProgress"`
	DLQ        int64 `json:"dlq"`
	Paused     bool  `json:"paused"`
}

// waiting is how many tasks the counters say are not finished.
func (q QueueStats) waiting() int64 { return q.Ready + q.Delayed + q.InProgress }

// NodeState is what one node answers from its own store once the run is
// over. Reads are local, so each node speaks for itself.
type NodeState struct {
	Node string `json:"node"`
	// Tasks holds every task the harness knows that this node returned,
	// by ID. A task the node answered 404 for is absent.
	Tasks map[string]Task `json:"tasks"`
	// Results holds the stored result of each task that has one.
	Results map[string]Result `json:"results"`
	// Queues holds the counters of each command of the workload.
	Queues map[string]QueueStats `json:"queues"`
}

// FinalState is the cluster after every fault is healed and the workers have
// drained the queues.
type FinalState struct {
	Nodes []NodeState `json:"nodes"`
}

// view returns the task as the first node that has it returns it.
func (f FinalState) view(id string) (Task, bool) {
	for _, n := range f.Nodes {
		if t, ok := n.Tasks[id]; ok {
			return t, true
		}
	}
	return Task{}, false
}

// result returns the task's result as the first node that has it returns it.
func (f FinalState) result(id string) (Result, bool) {
	for _, n := range f.Nodes {
		if r, ok := n.Results[id]; ok {
			return r, true
		}
	}
	return Result{}, false
}
