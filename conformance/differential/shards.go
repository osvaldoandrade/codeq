package differential

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A server can cut its store into shards. Which of them has a task follows from a hash, and
// most of what happens there is the same every time: lists, purges and requeues go through
// the shards in their order. What a server leaves to chance is in this file.

// shardOf returns the shard that has a task, or whatever else has this name: the 64 bit
// FNV-1a hash of it, modulo the number of shards. It is part of the format of a store,
// because a task is looked for where its ID leads.
func shardOf(name string, shards int) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return int(h.Sum64() % uint64(shards)) // #nosec G115 -- it is less than the number of shards.
}

// runLetters have the same two lowest bits. The hash of the shards multiplies with an odd
// number after each byte, so its own lowest bits come from those of the bytes alone.
const runLetters = "aeimquy"

// runName returns the name of the nth run of a pair. Whatever has such a name in it is on the
// same shard in every run, if there are two shards or four. So a sequence spreads its tasks
// alike when it runs again, and a shorter one shows the same difference.
func runName(n int) string {
	letters := make([]byte, 4)
	for i := len(letters) - 1; i >= 0; i-- {
		letters[i] = runLetters[n%len(runLetters)]
		n /= len(runLetters)
	}
	return "run" + string(letters)
}

// steered reports whether a step is a claim on servers with several shards. Each claim begins
// at another shard than the one before, whoever sends it, and a worker gets what it finds
// first. Where a server begins is its own affair.
func (r *run) steered(op *Op) bool {
	return r.pair.profile.shards > 1 && strings.HasPrefix(op.Route(), "POST "+base+claimPath)
}

// claimAttempts counts the looks for a task that a Go server has taken. Each of them begins
// one shard further than the last one, and the first at the second shard.
const claimAttempts = "codeq_claim_attempts_total"

var counted = regexp.MustCompile(`(?m)^` + claimAttempts + `\{[^}]*\} (\d+)$`)

// attempts returns how many of these a server has counted since its start. It is 0 for one that
// does not count them. It asks over the connection that all steps use: a new one for each claim
// would take the ports of the machine.
func (s *server) attempts(ctx context.Context) (int, error) {
	a := s.send(ctx, &request{method: http.MethodGet, path: "/metrics?name%5B%5D=" + claimAttempts, header: http.Header{}})
	if a.failure != nil {
		return 0, a.failure
	}
	total := 0
	for _, series := range counted.FindAllSubmatch(a.body, -1) {
		n, err := strconv.Atoi(string(series[1]))
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// inStep has the claims of a run begin at the same shard as in every other run, if the servers
// count them. Without that a sequence would hand out other tasks when it runs again.
func (r *run) inStep(ctx context.Context) error {
	shards := r.pair.profile.shards
	if shards < 2 {
		return nil
	}
	for _, s := range sides {
		attempts, err := r.pair.servers[s].attempts(ctx)
		if err != nil {
			return err
		}
		if err := r.claimNothing(ctx, s, (shards-attempts%shards)%shards); err != nil {
			return err
		}
	}
	return nil
}

// claimTwice sends a claim to the server under test, and then to the reference, when that is
// about to begin at the shard where the first task of the other answer is from. The shards
// before that one had nothing for the worker, so both have gone the same way.
func (r *run) claimTwice(ctx context.Context, requests [2]*request) (answers [2]*answer, err error) {
	shards := r.pair.profile.shards
	answers[candidate] = r.pair.servers[candidate].send(ctx, requests[candidate])
	if first := firstTask(answers[candidate]); first != "" {
		attempts, err := r.pair.servers[judge].attempts(ctx)
		if err != nil {
			return answers, err
		}
		ahead := shardOf(first, shards) - (attempts+1)%shards
		if err := r.claimNothing(ctx, judge, (ahead+shards)%shards); err != nil {
			return answers, err
		}
	}
	answers[judge] = r.pair.servers[judge].send(ctx, requests[judge])
	return answers, nil
}

// firstTask returns the ID of the first task that an answer to a claim hands out.
func firstTask(a *answer) string {
	var body answered
	if a.failure != nil || a.status != http.StatusOK || json.Unmarshal(a.body, &body) != nil {
		return ""
	}
	for _, id := range append([]string{body.ID}, body.taskIDs()...) {
		if id != "" {
			return id
		}
	}
	return ""
}

// claimNothing sends claims to one server for a queue that nobody fills.
func (r *run) claimNothing(ctx context.Context, s side, times int) error {
	if times == 0 {
		return nil
	}
	token, err := r.pair.issuer.token(idler, r.name, time.Now())
	if err != nil {
		return err
	}
	for range times {
		a := r.pair.servers[s].send(ctx, &request{
			method: http.MethodPost, path: base + claimPath, body: `{"commands":["nowhere"]}`,
			header: http.Header{authorization: {token}, contentType: {"application/json"}},
		})
		if a.failure != nil || a.status != http.StatusNoContent {
			return fmt.Errorf("the server %v answers %v to a claim for nothing", s, a)
		}
	}
	return nil
}

// parked is how many tasks of a queue a server has laid aside because their concurrency key has
// no room. It lays a task aside when a claim comes by, so the number says which shards the
// claims have looked into, and over a stream also how often a worker with a free place has
// looked again. It is compared where neither plays a part: one shard, and claims over HTTP.
var parked = regexp.MustCompile(`,"parked":\d+`)

// misplaced says which tasks are not on the shard that their ID leads to. Such a task is lost
// as soon as another server reads the store.
func misplaced(stores [2][]*entry, shards int) []*difference {
	var found []*difference
	for _, s := range sides {
		for _, e := range stores[s] {
			if e.key.kind != tasksField {
				continue
			}
			if right := shardOf(e.key.parts[0].text, shards); right != e.shard {
				found = append(found, &difference{"a task on another shard than its ID says", fmt.Sprintf("the server %v has on shard %d what belongs on %d: %v", s, e.shard, right, e)})
			}
		}
	}
	return found
}
