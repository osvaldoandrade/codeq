package pebble

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

func testMember(id string) membership.Member {
	return membership.Member{ID: id, RaftAddr: id + ":7000", HTTPAddr: "http://" + id + ":8080"}
}

// memberIDs returns the members the store names, in order.
func memberIDs(t *testing.T, store *MemberStore) []string {
	t.Helper()
	members, err := store.All()
	if err != nil {
		t.Fatal(err)
	}
	for id, m := range members {
		if m != testMember(id) {
			t.Fatalf("the record of %s is %s", id, m)
		}
	}
	return slices.Sorted(maps.Keys(members))
}

func TestMemberStoreKeepsOneRecordPerMember(t *testing.T) {
	ctx, db := context.Background(), openTestDB(t)
	store := NewMemberStore(db)
	writes := 0
	db.onWrite = func() { writes++ }
	if ids := memberIDs(t, store); len(ids) != 0 {
		t.Fatalf("a new store names %v", ids)
	}
	for _, step := range []struct {
		do     func() error
		want   []string
		writes int
	}{
		{func() error { return store.Put(ctx, testMember("n2")) }, []string{"n2"}, 1},
		{func() error { return store.Put(ctx, testMember("n1")) }, []string{"n1", "n2"}, 2},
		// What is there already is not written again: every repeated request
		// would be an entry in the log.
		{func() error { return store.Put(ctx, testMember("n1")) }, []string{"n1", "n2"}, 2},
		{func() error { return store.Delete(ctx, "n3") }, []string{"n1", "n2"}, 2},
		{func() error { return store.Delete(ctx, "n2") }, []string{"n1"}, 3},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		if ids := memberIDs(t, store); !slices.Equal(ids, step.want) || writes != step.writes {
			t.Fatalf("the store names %v after %d writes, want %v after %d", ids, writes, step.want, step.writes)
		}
	}
	moved := testMember("n1")
	moved.HTTPAddr = "https://elsewhere"
	if err := store.Put(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if members, err := store.All(); err != nil || members["n1"] != moved {
		t.Fatalf("after a new address: %v, %v", members, err)
	}
	// Another store over the same shard shares what is remembered.
	if members, err := NewMemberStore(db).All(); err != nil || members["n1"] != moved {
		t.Fatalf("in a second store: %v, %v", members, err)
	}
}

func TestMemberStoreRefusesWhatItCannotRead(t *testing.T) {
	ctx, db := context.Background(), openTestDB(t)
	store := NewMemberStore(db)
	if err := db.Set(memberKey("n1"), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	var malformed *membership.MalformedMemberError
	_, all := store.All()
	for name, err := range map[string]error{"read": all, "put": store.Put(ctx, testMember("n2")), "delete": store.Delete(ctx, "n2")} {
		if !errors.As(err, &malformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Only the leader writes, and a new leader decides from what the one before it
// has written.
func TestMembersOfANewLeader(t *testing.T) {
	ctx, f := context.Background(), newFailover(t)
	first, second := NewMemberStore(f.before.db), NewMemberStore(f.after.db)
	if err := first.Put(ctx, testMember("n4")); err != nil {
		t.Fatal(err)
	}
	if ids := memberIDs(t, second); len(ids) != 0 {
		t.Fatalf("the follower names %v already; the test needs it behind", ids)
	}
	if put, del := second.Put(ctx, testMember("n5")), second.Delete(ctx, "n4"); !isNotLeader(put) || !isNotLeader(del) {
		t.Fatalf("a follower wrote: %v and %v", put, del)
	}
	held, err := first.Leadership(ctx)
	if _, none := second.Leadership(ctx); err != nil || !isNotLeader(none) {
		t.Fatalf("leadership of the leader: %v, of the follower: %v", err, none)
	}
	f.elect()
	if next, err := second.Leadership(ctx); err != nil || next == held {
		t.Fatalf("the next leadership is %d, %v, after %d", next, err, held)
	}
	if err := second.Delete(ctx, "n4"); err != nil {
		t.Fatal(err)
	}
	if ids := memberIDs(t, second); len(ids) != 0 {
		t.Fatalf("the new leader left %v", ids)
	}
}

// A node hears of the members through the log. What it remembers has to go
// with every write that can change them, and only then.
func TestNoteAppliedForgetsTheMembers(t *testing.T) {
	db := openTestDB(t)
	store := NewMemberStore(db)
	set := func(id string) func(b *pebbledb.Batch) error {
		return func(b *pebbledb.Batch) error { return b.Set(memberKey(id), testMember(id).Encode(), nil) }
	}
	for _, tc := range []struct {
		name string
		fill func(b *pebbledb.Batch) error
		kept bool
		want []string
	}{
		{"a new member among other writes", func(b *pebbledb.Batch) error {
			return errors.Join(b.Set(KeyTask("t1"), []byte(`{}`), nil), set("n2")(b), b.Delete(KeyTask("t1"), nil))
		}, false, []string{"n1", "n2"}},
		{"a removed member", func(b *pebbledb.Batch) error { return b.Delete(memberKey("n1"), nil) }, false, nil},
		{"a task", func(b *pebbledb.Batch) error { return b.Set(KeyTask("t1"), memberKey("n1"), nil) }, true, []string{"n1"}},
		{"a topic", func(b *pebbledb.Batch) error { return b.Set(topicKey("acme.members"), []byte(`{}`), nil) }, true, []string{"n1"}},
		{"the deletion of the whole state", func(b *pebbledb.Batch) error { return b.DeleteRange([]byte("codeq/"), []byte("codeq0"), nil) }, false, nil},
		{"the deletion of a range before the members", func(b *pebbledb.Batch) error {
			return b.DeleteRange([]byte("codeq/a"), memberKeysStart, nil)
		}, true, []string{"n1"}},
		{"the deletion of a range after the members", func(b *pebbledb.Batch) error {
			return b.DeleteRange(memberKeysEnd, []byte("codeq/b"), nil)
		}, true, []string{"n1"}},
	} {
		raftWrite(t, db, func(b *pebbledb.Batch) error {
			return errors.Join(b.DeleteRange(memberKeysStart, memberKeysEnd, nil), set("n1")(b))
		})
		memberIDs(t, store)
		raftWrite(t, db, tc.fill)
		if _, _, kept := store.cache.get(); kept != tc.kept {
			t.Errorf("%s: in memory = %v, want %v", tc.name, kept, tc.kept)
		}
		if ids := memberIDs(t, store); !slices.Equal(ids, tc.want) {
			t.Errorf("%s: the store names %v, want %v", tc.name, ids, tc.want)
		}
	}
	for name, repr := range map[string][]byte{"a replaced state": nil, "writes that cannot be read": append(make([]byte, 12), 0xff, 0xff)} {
		memberIDs(t, store)
		db.NoteApplied(repr)
		if _, _, kept := store.cache.get(); kept {
			t.Errorf("%s: the members are still in memory", name)
		}
	}
}

// Records that were read before a write must not be remembered after it.
func TestMembersReadBeforeAWriteAreNotKept(t *testing.T) {
	c := &memberCache{}
	_, writes, _ := c.get()
	c.reset()
	c.keep(map[string]membership.Member{"n1": testMember("n1")}, writes)
	if _, _, found := c.get(); found {
		t.Fatal("outdated records were kept")
	}
}

func TestMemberStoreAnswersAfterTheStoreClosed(t *testing.T) {
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemberStore(db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.All(); !errors.Is(err, ErrClosed) {
		t.Fatalf("All on a closed store = %v", err)
	}
}
