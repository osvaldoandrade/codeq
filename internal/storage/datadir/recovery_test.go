package datadir

import (
	"reflect"
	"strings"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// A node remembers what it was told to do at its next start until it has done
// it, and the last order counts.
func TestARecoveryWaitsForTheNextStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	expect := func(want membership.Recovery) {
		t.Helper()
		store := openStore(t, dir)
		defer closeStore(t, store)
		if got, err := Recovery(store.DB()); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("the recovery is %+v, %v, want %+v", got, err, want)
		}
		if data, err := holdsData(store.DB()); err != nil || data {
			t.Errorf("the recovery counts as data: %v, %v", data, err)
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
		return membership.Recovery{Lost: lost, Groups: []membership.Remainder{
			{Last: membership.Entry{Index: 7, Term: 2}, Servers: []membership.Server{{ID: "n1", RaftAddr: "host-1:7000", Voter: true}}},
		}}
	}

	expect(membership.Recovery{})
	for _, lost := range [][]string{{"n3"}, {"n2", "n3"}} {
		change(func(first *pebbledb.DB) error { return PlanRecovery(first, plan(lost...)) })
		expect(plan(lost...))
	}
	change(EndRecovery)
	expect(membership.Recovery{})
	change(EndRecovery) // a start that was interrupted ends it again
}

func TestARecoveryThatCannotBeRead(t *testing.T) {
	t.Parallel()
	store := openStore(t, t.TempDir())
	if err := store.DB().Set(recoveryKey, []byte("n3"), pebbledb.Sync); err != nil {
		t.Fatal(err)
	}
	if _, err := Recovery(store.DB()); err == nil || !strings.Contains(err.Error(), "read the planned recovery") {
		t.Errorf("a recovery that is no JSON: %v", err)
	}
	closeStore(t, store)
}
