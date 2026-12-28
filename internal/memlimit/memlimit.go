// Package memlimit sizes CodeQ's memory consumers from the container limit.
//
// Pebble's block cache and memtables were fixed (256 MiB + 64 MiB per
// shard), which alone exceeds a 512 MiB container limit once the Go heap is
// added, so voters were OOMKilled under load. The server now reads the
// cgroup memory limit, derives conservative per-shard sizes from it and sets
// the Go runtime soft limit (GOMEMLIMIT) below it. CodeQ builds with
// CGO_ENABLED=0, so Pebble's manual allocations live on the Go heap and are
// governed by that soft limit too. Explicit overrides always win.
package memlimit

import (
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/cgroup"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

const (
	// DefaultGoMemLimitFraction keeps the Go soft limit at 70% of the
	// container limit, leaving headroom for stacks, OS buffers and spikes.
	DefaultGoMemLimitFraction = 0.70

	mib = int64(1 << 20)
	// The block cache gets 15% of the limit, within [8 MiB, 256 MiB].
	cacheFraction = 0.15
	minCacheBytes = 8 * mib
	maxCacheBytes = 256 * mib
	// One memtable gets 1/32 of the limit, within [4 MiB, 64 MiB]. Pebble
	// may hold up to two queued memtables plus the mutable one.
	memTableDivisor  = 32
	memTablesInRAM   = 3
	minMemTableBytes = 4 * mib
	maxMemTableBytes = 64 * mib
	// cgroup v1 reports "unlimited" as a huge page-aligned value.
	unlimitedV1 = int64(1) << 62

	goMemLimitEnv = "GOMEMLIMIT"
)

// Sources reported by Resolve and ApplyGoMemLimit.
const (
	SourceConfig  = "config"      // explicit memory.limitBytes
	SourceCgroup  = "cgroup"      // cgroup v2/v1 limit file
	SourceNone    = "none"        // no limit known / none applied
	SourceEnv     = goMemLimitEnv // explicit GOMEMLIMIT honored
	SourceDerived = "derived"     // fraction × container limit
)

// Source locates the cgroup filesystem. Zero values select the real paths.
type Source cgroup.Source

// Limit returns the memory limit of this process's cgroup. ok is false
// when there is no limit ("max"/unlimited) or no cgroup filesystem.
// cgroup v2 is tried first, then v1.
func (s Source) Limit() (limit int64, ok bool, err error) {
	raw, found, err := cgroup.Source(s).V2("memory.max")
	if !found {
		raw, found, err = cgroup.Source(s).V1("memory", "memory.limit_in_bytes")
	}
	if err != nil || !found {
		return 0, false, err
	}
	return ParseLimit(raw)
}

// ParseLimit parses a cgroup memory limit value: "max" (v2) or a byte
// count. Values at or above the v1 "unlimited" sentinel are unlimited.
func ParseLimit(raw string) (limit int64, ok bool, err error) {
	v := strings.TrimSpace(raw)
	if v == "max" {
		return 0, false, nil
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("memlimit: invalid cgroup limit %q", v)
	}
	if n == 0 || n >= uint64(unlimitedV1) {
		return 0, false, nil
	}
	return int64(n), true, nil // #nosec G115 -- n < 1<<62 checked above
}

// Resolve picks the effective container limit: an explicit positive
// override, else the cgroup limit. source names where it came from.
func Resolve(explicit int64, src Source) (limit int64, source string, err error) {
	if explicit > 0 {
		return explicit, SourceConfig, nil
	}
	limit, ok, err := src.Limit()
	if err != nil {
		return 0, SourceNone, err
	}
	if !ok {
		return 0, SourceNone, nil
	}
	return limit, SourceCgroup, nil
}

// Overrides are explicit per-shard Pebble sizes; zero derives them.
type Overrides struct {
	CacheBytes    int64
	MemTableBytes int64
}

// Plan is the per-shard Pebble sizing for one process.
type Plan struct {
	LimitBytes            int64 // 0 = unlimited/unknown
	Shards                int
	CacheBytesPerShard    int64
	MemTableBytesPerShard uint64
	// FloorApplied is true when the limit is too small for the shard count
	// and a derived (not overridden) per-shard size was raised to its
	// floor, so Pebble gets a larger share of the limit than intended.
	// This happens when Autopilot sets limit = a small request.
	FloorApplied bool
	// MinSafeLimitBytes is the smallest limit at which no derived size
	// hits its floor for this shard count; 0 when every size is overridden
	// or the per-process ceilings cannot be split that many ways.
	MinSafeLimitBytes int64
}

// PebbleBytes is the worst-case Pebble memory of the plan: per shard, the
// block cache plus the mutable and two queued memtables.
func (p Plan) PebbleBytes() int64 {
	perShard := p.CacheBytesPerShard + memTablesInRAM*int64(min(p.MemTableBytesPerShard, uint64(math.MaxInt64/8))) // #nosec G115 -- bounded above
	return int64(max(p.Shards, 1)) * perShard
}

// Derive sizes each Pebble shard from the container limit. Without a limit
// it keeps the legacy fixed sizes so unconstrained hosts and benchmarks are
// unchanged. With a limit the totals are split across shards; per-shard
// floors keep a shard functional. Explicit overrides are per shard.
func Derive(limit int64, shards int, o Overrides) Plan {
	if shards < 1 {
		shards = 1
	}
	p := Plan{LimitBytes: max(limit, 0), Shards: shards, CacheBytesPerShard: maxCacheBytes, MemTableBytesPerShard: uint64(maxMemTableBytes)}
	if limit > 0 {
		cacheTotal := clamp(int64(float64(limit)*cacheFraction), minCacheBytes, maxCacheBytes)
		memTotal := clamp(limit/memTableDivisor, minMemTableBytes, maxMemTableBytes)
		p.CacheBytesPerShard = roundMiB(max(cacheTotal/int64(shards), minCacheBytes))
		p.MemTableBytesPerShard = uint64(roundMiB(max(memTotal/int64(shards), minMemTableBytes))) // #nosec G115 -- roundMiB returns at least 1 MiB
		p.FloorApplied, p.MinSafeLimitBytes = floorCheck(limit, shards, o)
	}
	if o.CacheBytes > 0 {
		p.CacheBytesPerShard = o.CacheBytes
	}
	if o.MemTableBytes > 0 {
		p.MemTableBytesPerShard = uint64(o.MemTableBytes) // #nosec G115 -- positive, checked above
	}
	return p
}

// floorCheck reports whether a derived per-shard size falls below its floor
// at this limit and the smallest limit that avoids every floor.
func floorCheck(limit int64, shards int, o Overrides) (floored bool, minSafe int64) {
	n := int64(shards)
	reachable := true
	if o.CacheBytes <= 0 {
		floored = floored || float64(limit)*cacheFraction < float64(minCacheBytes*n)
		minSafe = max(minSafe, int64(math.Ceil(float64(minCacheBytes*n)/cacheFraction)))
		reachable = reachable && minCacheBytes*n <= maxCacheBytes
	}
	if o.MemTableBytes <= 0 {
		floored = floored || limit/memTableDivisor < minMemTableBytes*n
		minSafe = max(minSafe, minMemTableBytes*n*memTableDivisor)
		reachable = reachable && minMemTableBytes*n <= maxMemTableBytes
	}
	if !reachable {
		return true, 0
	}
	return floored, minSafe
}

func clamp(v, lo, hi int64) int64 { return min(max(v, lo), hi) }

func roundMiB(v int64) int64 { return max(v/mib*mib, mib) }

// GoMemLimit is fraction × limit; an invalid fraction selects the default.
func GoMemLimit(limit int64, fraction float64) int64 {
	if fraction <= 0 || fraction > 1 {
		fraction = DefaultGoMemLimitFraction
	}
	return int64(float64(limit) * fraction)
}

// ApplyGoMemLimit sets the Go runtime soft memory limit to fraction × limit
// unless GOMEMLIMIT is set in the environment (the operator's explicit
// value, already applied by the runtime, always wins) or no limit is known.
// It returns the limit in effect and its source: "GOMEMLIMIT", "derived"
// or "none".
func ApplyGoMemLimit(limit int64, fraction float64, lookupEnv func(string) (string, bool)) (int64, string) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	if v, ok := lookupEnv(goMemLimitEnv); ok && strings.TrimSpace(v) != "" {
		return debug.SetMemoryLimit(-1), SourceEnv
	}
	if limit <= 0 {
		return debug.SetMemoryLimit(-1), SourceNone
	}
	target := GoMemLimit(limit, fraction)
	if target <= 0 || target == math.MaxInt64 {
		return debug.SetMemoryLimit(-1), SourceNone
	}
	debug.SetMemoryLimit(target)
	return target, SourceDerived
}

// Report describes the memory configuration applied to the process.
type Report struct {
	LimitBytes    int64  // container limit; 0 = unlimited/unknown
	LimitSource   string // "config", "cgroup" or "none"
	GoLimitBytes  int64  // Go soft limit in effect (math.MaxInt64 = none)
	GoLimitSource string // "GOMEMLIMIT", "derived" or "none"
}

// ConfigureProcess resolves the container limit, applies the Go soft limit
// and publishes both as metrics. A detection error is returned for logging;
// the process then runs with the runtime's existing limit.
func ConfigureProcess(explicit int64, fraction float64, src Source, lookupEnv func(string) (string, bool)) (Report, error) {
	limit, source, err := Resolve(explicit, src)
	applied, how := ApplyGoMemLimit(limit, fraction, lookupEnv)
	metrics.MemoryContainerLimitBytes.Set(float64(limit))
	if applied == math.MaxInt64 {
		metrics.MemoryGoLimitBytes.Set(0)
	} else {
		metrics.MemoryGoLimitBytes.Set(float64(applied))
	}
	return Report{LimitBytes: limit, LimitSource: source, GoLimitBytes: applied, GoLimitSource: how}, err
}
