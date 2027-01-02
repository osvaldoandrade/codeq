package differential

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// TestEveryRunHasItsTasksOnTheSameShards needs a name in front, as the keys of the store have
// one.
func TestEveryRunHasItsTasksOnTheSameShards(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for n := range 400 {
		name := runName(n)
		if seen[name] || len(name) != len(tenantA)-len("-a") {
			t.Fatalf("run %d is called %q", n, name)
		}
		seen[name] = true
		for _, shards := range []int{halves.shards, quarters.shards} {
			for _, text := range []string{"%s.job-3", "%s-a/render/c1", "codeq/dedupe/render/%s-b/d1"} {
				first, now := shardOf(fmt.Sprintf(text, runName(0)), shards), shardOf(fmt.Sprintf(text, name), shards)
				if first != now {
					t.Fatalf("%q is on shard %d of %d for %s, and on %d for the first run", text, now, shards, name, first)
				}
			}
		}
	}
}

// TestNoShardIsLeftToChance reads every body that creates a task on servers with several
// shards.
func TestNoShardIsLeftToChance(t *testing.T) {
	t.Parallel()
	chosen := regexp.MustCompile(`"(?:taskId|messageId|idempotencyKey|deduplicationKey|concurrencyKey)":"[^"]`)
	for seed := range uint64(200) {
		for _, op := range generateSharded(seed).Ops {
			path := strings.TrimPrefix(op.Path, base)
			items := []string{op.Body}
			switch {
			case path == tasksPath+"/batch":
				items = strings.SplitAfter(op.Body, `{"command":`)[1:]
			case op.Body == "" || path != tasksPath && !strings.HasSuffix(path, "/publish"):
				continue
			}
			for _, item := range items {
				if !chosen.MatchString(item) {
					t.Errorf("seed %d: nothing says where this task goes: %v", seed, &op)
				}
			}
		}
	}
}
