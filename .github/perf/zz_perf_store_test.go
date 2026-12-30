//go:build bench

package pebble

// Not part of the repository. The workflow of the branch trial/perf-full copies
// this file into internal/storage/adapter/pebble of each build that it measures.

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/google/uuid"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
)

// perfWork is what Pebble says it has done for a store, added up over the times
// that the store was open.
type perfWork struct {
	flushes, compactions, moves, deleteOnly, elisionOnly, readTriggered int64
	flushed, compacted, wal                                             uint64 // bytes written by flushes, by compactions and into the log
	hits, misses                                                        int64  // blocks found in the cache of the store, and not
	disk                                                                uint64 // bytes on the disk, when the store was last looked at
	files, level0                                                       int64  // tables then, and those of them in level 0
	tombstones                                                          uint64
}

func (w *perfWork) add(m *pebbledb.Metrics) {
	total := m.Total()
	w.flushes += m.Flush.Count
	w.compactions += m.Compact.Count
	w.moves += m.Compact.MoveCount
	w.deleteOnly += m.Compact.DeleteOnlyCount
	w.elisionOnly += m.Compact.ElisionOnlyCount
	w.readTriggered += m.Compact.ReadCount
	// The total of Pebble counts the log with the flushes, so the levels are added up here.
	for _, level := range m.Levels {
		w.flushed += level.BytesFlushed
		w.compacted += level.BytesCompacted
	}
	w.wal += m.WAL.BytesWritten
	w.hits += m.BlockCache.Hits
	w.misses += m.BlockCache.Misses
	w.disk, w.files, w.level0, w.tombstones = m.DiskSpaceUsage(), total.NumFiles, m.Levels[0].NumFiles, m.Keys.TombstoneCount
}

func (w *perfWork) line(ids, phase string, tasks int, rate float64) string {
	return fmt.Sprintf("STORE ids=%s phase=%s tasks=%d rate=%.0f flushes=%d compactions=%d moves=%d delete_only=%d elision_only=%d read_triggered=%d"+
		" flushed_bytes=%d compacted_bytes=%d wal_bytes=%d hits=%d misses=%d disk_bytes=%d files=%d level0_files=%d tombstones=%d",
		ids, phase, tasks, rate, w.flushes, w.compactions, w.moves, w.deleteOnly, w.elisionOnly, w.readTriggered,
		w.flushed, w.compacted, w.wal, w.hits, w.misses, w.disk, w.files, w.level0, w.tombstones)
}

func perfSetting(name string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return fallback
}

// TestPerfBacklogStore is TestBacklogBench with half as many turns, and says what
// Pebble did meanwhile: the flushes and the compactions, the bytes that they
// wrote, the blocks that the cache of the store had and had not, and the size of
// the store. A store is closed after each turn, as in that benchmark, so the
// counts of every time that it was open are added up. What a compaction does
// while the store is being closed is not in them.
func TestPerfBacklogStore(t *testing.T) {
	backlog, rounds := perfSetting("PERF_BACKLOG", 2_000_000), perfSetting("PERF_TURNS", 10)
	stores := []*backlogStore{{name: "in order", newID: coretask.NewID}, {name: "random", newID: uuid.NewString}}
	names := []string{"in-order", "random"}
	planted, claimed := make([]perfWork, len(stores)), make([]perfWork, len(stores))
	for i, s := range stores {
		s.path = t.TempDir()
		s.open(t, func() {
			s.plant(t, backlog)
			m := s.repo.db.Raw().Metrics()
			planted[i].add(m)
			fmt.Printf("PEBBLE %s after the backlog was planted\n%s\n", names[i], m)
		})
	}
	for round := range rounds {
		for i := range stores {
			k := (round + i) % 2
			s := stores[k]
			s.open(t, func() {
				s.rates = append(s.rates, s.consume(t, benchTurn))
				m := s.repo.db.Raw().Metrics()
				claimed[k].add(m)
				if round == rounds-1 {
					fmt.Printf("PEBBLE %s at the end of the last turn\n%s\n", names[k], m)
				}
			})
		}
	}
	for i, s := range stores {
		slices.Sort(s.rates)
		fmt.Println(planted[i].line(names[i], "plant", backlog, 0))
		fmt.Println(claimed[i].line(names[i], "claims", len(s.claims), s.rates[len(s.rates)/2]))
	}
}
