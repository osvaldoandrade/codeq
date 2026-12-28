package datadir

import (
	"reflect"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// A node remembers what it was told to do at its next start until it begins with it,
// and the last order counts. What the cluster has been through it never forgets.
func TestARecoveryWaitsForTheNextStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	expect := func(plan membership.Recovery, history membership.History) {
		t.Helper()
		store := openStore(t, dir)
		defer closeStore(t, store)
		if got, err := Recovery(store.DB()); err != nil || !reflect.DeepEqual(got, plan) {
			t.Errorf("the recovery is %+v, %v, want %+v", got, err, plan)
		}
		if got, err := History(store.DB()); err != nil || !reflect.DeepEqual(got, history) {
			t.Errorf("the history is %+v, %v, want %+v", got, err, history)
		}
		if data, err := holdsData(store.DB()); err != nil || data {
			t.Errorf("either of them counts as data: %v, %v", data, err)
		}
	}
	change := func(fn func(first *pebbledb.DB) error) {
		t.Helper()
		store := openStore(t, dir)
		defer closeStore(t, store)
		if err := fn(store.DB()); err != nil {
			t.Fatal(err)
		}
	}
	plan := func(lost ...string) membership.Recovery {
		return membership.Recovery{Lost: lost, Ends: []membership.Entry{{Index: 7, Term: 2}}, At: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	}

	none := membership.History{}
	expect(membership.Recovery{}, none)
	for _, lost := range [][]string{{"n3"}, {"n2", "n3"}} {
		change(func(first *pebbledb.DB) error { return PlanRecovery(first, plan(lost...)) })
		expect(plan(lost...), none)
	}
	change(DropRecovery)
	expect(membership.Recovery{}, none)

	change(func(first *pebbledb.DB) error { return PlanRecovery(first, plan("n3")) })
	begun := membership.History{Losses: []string{"n3"}, Stayed: []string{"n1", "n2"}, Phase: membership.Recovering}
	change(func(first *pebbledb.DB) error { return BeginRecovery(first, begun) })
	expect(membership.Recovery{}, begun)
	change(func(first *pebbledb.DB) error { return KeepHistory(first, begun.Recovered()) })
	expect(membership.Recovery{}, begun.Recovered())
}

func TestARecoveryThatCannotBeRead(t *testing.T) {
	t.Parallel()
	store := openStore(t, t.TempDir())
	defer closeStore(t, store)
	for _, key := range [][]byte{recoveryKey, historyKey} {
		if err := store.DB().Set(key, []byte("n3"), pebbledb.Sync); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Recovery(store.DB()); err == nil || !strings.Contains(err.Error(), "read the planned recovery") {
		t.Errorf("a recovery that is no JSON: %v", err)
	}
	if _, err := History(store.DB()); err == nil || !strings.Contains(err.Error(), "read the history of the cluster") {
		t.Errorf("a history that is no JSON: %v", err)
	}
}
