//go:build chaos && unix

package chaos

import (
	"fmt"
	"sync"
	"time"
)

// collectors is how many requests the harness sends to one node at a time
// while it reads the final state.
const collectors = 8

// collect reads, from every node's own store, every task the run knows of.
// The nodes are given time to converge: a task that still differs between
// nodes is read again until it does not or convergeTimeout passes, and what
// is returned then is what the checker judges.
func (s *scenario) collect() (FinalState, error) {
	ids, err := s.knownTasks()
	if err != nil {
		return FinalState{}, err
	}
	final := FinalState{}
	for _, node := range s.cluster.ids {
		final.Nodes = append(final.Nodes, NodeState{Node: node, Tasks: map[string]Task{}, Results: map[string]Result{}, Queues: map[string]QueueStats{}})
	}
	with := s.newReaders()
	defer with.close()
	pending := ids
	deadline := time.Now().Add(convergeTimeout)
	for {
		if err := s.read(with, &final, pending); err != nil {
			return final, err
		}
		pending = differing(final, ids)
		if len(pending) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(pending) > 0 {
		s.t.Logf("%d tasks still differ between nodes %s after the drain", len(pending), convergeTimeout)
	}
	return final, s.readQueues(&final)
}

// knownTasks returns the ID of every task the run can know of: those the
// history names, those a schedule says it created, those a create named whatever
// became of it, those a callback was about, those an answer to a publish names, and
// those any node still lists in a queue or in the dead-letter queue. Of the queue
// of a subscription it takes the finished tasks as well: only so does a task show
// that a message has left where it should have left none.
func (s *scenario) knownTasks() ([]string, error) {
	seen := map[string]bool{}
	for _, op := range s.history.Ops() {
		if op.Task != nil {
			seen[op.Task.ID] = true
		}
		if op.Kind == KindCreate || op.Kind == KindCallback {
			seen[op.TaskID] = true
		}
		if op.Published != nil {
			for _, task := range op.Published.Tasks {
				seen[task.ID] = true
			}
		}
		if op.Schedule != nil {
			seen[op.Schedule.LastTaskID] = true
			for _, run := range op.Schedule.RecentRuns {
				seen[run.TaskID] = true
			}
		}
	}
	delete(seen, "") // a create that names no task, a schedule that has not fired, a slot without a task
	for _, node := range s.cluster.ids {
		for _, cmd := range s.queues() {
			states := append([]string{"dlq"}, unfinishedStates...)
			if _, name := subscriptionOf(cmd); name != "" {
				states = append(states, finishedStates...)
			}
			for _, state := range states {
				tasks, err := s.api.ListTasks(node, cmd, state)
				if err != nil {
					return nil, err
				}
				for _, t := range tasks {
					seen[t.ID] = true
				}
			}
		}
	}
	return sortedKeys(seen), nil
}

// finishedStates are the states in which a node lists the tasks that have ended.
var finishedStates = []string{"completed", "failed", "cancelled"}

// readers holds the clients that read the final state: a few per node,
// each used by one goroutine and kept across the rounds of collect.
type readers map[string][]*api

func (s *scenario) newReaders() readers {
	out := readers{}
	for _, node := range s.cluster.ids {
		for range collectors {
			out[node] = append(out[node], s.api.session())
		}
	}
	return out
}

func (r readers) close() {
	for _, clients := range r {
		for _, c := range clients {
			c.close()
		}
	}
}

// read fetches the given tasks and their results from every node.
func (s *scenario) read(with readers, final *FinalState, ids []string) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	for i := range final.Nodes {
		state := &final.Nodes[i]
		work := make(chan string)
		for _, client := range with[state.Node] {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for id := range work {
					t, r, err := readTask(client, state.Node, id)
					mu.Lock()
					if err != nil && first == nil {
						first = err
					}
					delete(state.Tasks, id)
					delete(state.Results, id)
					if t != nil {
						state.Tasks[id] = *t
					}
					if r != nil {
						state.Results[id] = *r
					}
					mu.Unlock()
				}
			}()
		}
		go func() {
			for _, id := range ids {
				work <- id
			}
			close(work)
		}()
	}
	wg.Wait()
	return first
}

// readTask reads one task and its result from one node, retrying a read
// that fails for a reason other than the node's answer.
func readTask(client *api, node, id string) (*Task, *Result, error) {
	var lastErr error
	for range 5 {
		t, r, err := client.GetTaskAndResult(node, id)
		if err == nil {
			return t, r, nil
		}
		lastErr = err
		time.Sleep(200 * time.Millisecond)
	}
	return nil, nil, fmt.Errorf("read task %s from %s: %w", id, node, lastErr)
}

// differing returns the tasks whose view or result is not the same on every
// node.
func differing(final FinalState, ids []string) []string {
	var out []string
	for _, id := range ids {
		first, has := final.Nodes[0].Tasks[id]
		result, hasResult := final.Nodes[0].Results[id]
		for _, n := range final.Nodes[1:] {
			t, ok := n.Tasks[id]
			r, okResult := n.Results[id]
			if ok != has || okResult != hasResult || (ok && !first.same(t)) || r != result {
				out = append(out, id)
				break
			}
		}
	}
	return out
}

// readQueues reads the counters of every command from every node. Like the
// tasks, counters that differ are read again for a while before they are
// taken as final.
func (s *scenario) readQueues(final *FinalState) error {
	deadline := time.Now().Add(convergeTimeout)
	for {
		same := true
		for i := range final.Nodes {
			for _, cmd := range s.queues() {
				q, err := s.api.QueueStats(final.Nodes[i].Node, cmd)
				if err != nil {
					return err
				}
				final.Nodes[i].Queues[cmd] = q
				same = same && q == final.Nodes[0].Queues[cmd]
			}
		}
		if same || time.Now().After(deadline) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
}
