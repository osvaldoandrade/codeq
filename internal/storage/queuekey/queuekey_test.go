package queuekey

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// key writes a key of the index the way the storage adapter does.
func key(command, tenant, mark, fixed, id string) []byte {
	return []byte(Prefix + command + "/" + tenant + mark + fixed + id)
}

// order is the raw form of a sequence or a score, with the slash behind it.
func order(n uint64) string {
	return string(binary.BigEndian.AppendUint64(nil, n)) + "/"
}

func TestReadTakesAKeyApart(t *testing.T) {
	for _, tc := range []struct {
		key  []byte
		want Entry
	}{
		{key("render", "acme", Pending, "\x07/"+order(42), "t1"), Entry{Command: []byte("render"), Tenant: []byte("acme"), State: domain.QueueStateReady, Priority: 7, Order: 42, ID: []byte("t1")}},
		{key("render", "_", Delayed, order(1700000000), "t1"), Entry{Command: []byte("render"), State: domain.QueueStateDelayed, Order: 1700000000, ID: []byte("t1")}},
		{key("pending", "pending", Inprog, "", "dlq"), Entry{Command: []byte("pending"), Tenant: []byte("pending"), State: domain.QueueStateInProgress, ID: []byte("dlq")}},
		{key("pending", "dlq", DLQ, "", "t1"), Entry{Command: []byte("pending"), Tenant: []byte("dlq"), State: domain.QueueStateDLQ, ID: []byte("t1")}},
		{key("done", "done", Done, order(1700000000), "t1"), Entry{Command: []byte("done"), Tenant: []byte("done"), State: Finished, Order: 1700000000, ID: []byte("t1")}},
	} {
		got, ok := Read(tc.key)
		if !ok || !bytes.Equal(got.Command, tc.want.Command) || !bytes.Equal(got.Tenant, tc.want.Tenant) || !bytes.Equal(got.ID, tc.want.ID) ||
			got.State != tc.want.State || got.Priority != tc.want.Priority || got.Order != tc.want.Order {
			t.Errorf("%q: %+v ok=%v, want %+v", tc.key, got, ok, tc.want)
		}
	}
}

func TestReadRefusesOtherKeys(t *testing.T) {
	for _, k := range []string{
		"", "codeq", "codeq/tasks/t1", "codeq/q", "codeq/q/", "codeq/q/t1",
		"codeq/q/render/t1", "codeq/q/render/acme/t1", "codeq/q/render/acme/other/t1",
		"codeq/q/render/dlq/t1",                        // no tenant
		"codeq/q/jobs/eu/acme/dlq/t1",                  // a slash in the command
		"codeq/q//dlq/t1",                              // an empty one
		"codeq/q/render/acme/dlq/",                     // no ID
		"codeq/q/render/acme/pending/t1",               // no priority and no sequence
		"codeq/q/render/acme/pending/\x0a/12345678/",   // no ID
		"codeq/q/render/acme/pending/\x0a/12345678/t1", // no such priority
		"codeq/q/render/acme/pending/\x05-12345678/t1",
		"codeq/q/render/acme/delayed/1234567/t1", // a byte short
		"codeq/q/render/acme/done/12345678/t1",   // no time
	} {
		if e, ok := Read([]byte(k)); ok {
			t.Errorf("%q is read as %+v", k, e)
		}
	}
}

// TestRawBytesThatSpellAState: the sequence, the score and the time of a key
// can hold the name of a state. The key is still the one of its queue, because
// no command holds a slash.
func TestRawBytesThatSpellAState(t *testing.T) {
	for name, tc := range map[string]struct {
		key   []byte
		state domain.QueueState
	}{
		"a sequence that spells a dead letter":         {key("jobs", "eu", Pending, "\x05/acme/dlq/", "t1"), domain.QueueStateReady},
		"a sequence that spells a lease":               {key("jobs", "eu", Pending, "\x05/_/inprog/", "t1"), domain.QueueStateReady},
		"a score that spells a dead letter is no time": {key("jobs", "eu", Delayed, "acme/dlq/", "t1"), domain.QueueStateDelayed},
		"a time that ends like a dead letter":          {key("jobs", "eu", Delayed, "\x00\x00\x00\x01/dlq/", "t1"), domain.QueueStateDelayed},
		"a finish that ends like a dead letter":        {key("jobs", "eu", Done, "\x00\x00\x00\x01/dlq/", "t1"), Finished},
	} {
		if e, ok := Read(tc.key); !ok || string(e.Command) != "jobs" || string(e.Tenant) != "eu" || e.State != tc.state || string(e.ID) != "t1" {
			t.Errorf("%s: %q is read as %+v, %v", name, tc.key, e, ok)
		}
	}
}

// TestReadAllocatesNothing: every key of the index is read at a start.
func TestReadAllocatesNothing(t *testing.T) {
	for _, k := range [][]byte{
		key("render", "acme", Pending, "\x05/"+order(1), "t1"), key("render", "pending", Pending, "\x05/"+order('/'), "t1"),
		key("delayed", "acme", Delayed, order(1700000000), "t1"), key("inprog", "inprog", Inprog, "", "t1"),
		key("pending", "_", DLQ, "", "t1"), key("render", "done", Done, order(1700000000), "t1"),
	} {
		if n := testing.AllocsPerRun(100, func() {
			if _, ok := Read(k); !ok {
				t.Fatalf("%q is not read", k)
			}
		}); n != 0 {
			t.Errorf("%q: %v allocations, want none", k, n)
		}
	}
}

// TestBehindEndsAQueueInItsState: every entry of the same queue and state sorts
// before the key.
func TestBehindEndsAQueueInItsState(t *testing.T) {
	for _, tc := range []struct {
		first, last []byte
	}{
		{key("jobs", "eu", Pending, "\x00/"+order(0), "a"), key("jobs", "eu", Pending, "\x09/"+order(math.MaxUint64), "\xff")},
		{key("jobs", "_", Delayed, order(0), "a"), key("jobs", "_", Delayed, order(TimeEnd-1), "\xff")},
		{key("jobs", "eu", Done, order(0), "a"), key("jobs", "eu", Done, order(TimeEnd-1), "\xff")},
	} {
		first, ok := Read(tc.first)
		last, also := Read(tc.last)
		if !ok || !also {
			t.Fatalf("%q or %q is not read", tc.first, tc.last)
		}
		behind := first.Behind()
		if !bytes.Equal(behind, last.Behind()) || bytes.Compare(tc.last, behind) >= 0 {
			t.Errorf("%q and %q end at %q and %q", tc.first, tc.last, behind, last.Behind())
		}
	}
	for _, k := range [][]byte{key("jobs", "eu", Inprog, "", "t1"), key("jobs", "eu", DLQ, "", "t1")} {
		if e, ok := Read(k); !ok || e.Behind() != nil {
			t.Errorf("%q ends at %q, want no key", k, e.Behind())
		}
	}
}

// FuzzRead: whatever the bytes are, Read does not fail, and a key it reads is
// the key of the entry it returns.
func FuzzRead(f *testing.F) {
	for _, k := range [][]byte{
		key("render", "acme", Pending, "\x05/"+order(1), "t1"), key("pending", "pending", Pending, "\x00/"+order('/'), "t1"),
		key("delayed", "acme", Delayed, order(1700000000), "t1"), key("a/b/delayed", "acme", DLQ, "", "t1"),
		key("jobs", "eu", Delayed, "acme/dlq/", "t1"), []byte("codeq/q/pending/"), []byte("codeq/q//"),
		key("done", "done", Done, order(1700000000), "t1"),
	} {
		f.Add(k)
	}
	f.Fuzz(func(t *testing.T, k []byte) {
		e, ok := Read(k)
		if !ok {
			return
		}
		if bytes.IndexByte(e.Command, '/') >= 0 || bytes.IndexByte(e.Tenant, '/') >= 0 {
			t.Fatalf("%q is read as %+v, with a slash in a name", k, e)
		}
		name := string(e.Tenant)
		if name == "" {
			name = NoTenant
		}
		mark, fixed := map[domain.QueueState]string{
			domain.QueueStateReady: Pending, domain.QueueStateDelayed: Delayed, domain.QueueStateInProgress: Inprog, domain.QueueStateDLQ: DLQ,
			Finished: Done,
		}[e.State], ""
		switch e.State {
		case domain.QueueStateReady:
			fixed = string([]byte{byte(e.Priority), '/'}) + order(e.Order)
		case domain.QueueStateDelayed, Finished:
			fixed = order(e.Order)
		default:
		}
		if again := key(string(e.Command), name, mark, fixed, string(e.ID)); !bytes.Equal(again, k) {
			t.Fatalf("%q is read as %+v, which is %q", k, e, again)
		}
		late := e.State == domain.QueueStateDelayed && e.Order >= TimeEnd // a score that is no time
		if behind := e.Behind(); behind != nil && !late && bytes.Compare(k, behind) >= 0 {
			t.Fatalf("%q is not before %q", k, behind)
		}
	})
}

func BenchmarkRead(b *testing.B) {
	id := "5f0c1a4e-0000-4000-8000-000000000001"
	for name, k := range map[string][]byte{
		"ready": key("generate_master", "tenant-01", Pending, "\x05/"+order(123456), id), "delayed": key("generate_master", "tenant-01", Delayed, order(1700000000), id),
		"inprog": key("generate_master", "tenant-01", Inprog, "", id), "dlq": key("generate_master", "tenant-01", DLQ, "", id),
		"done": key("generate_master", "tenant-01", Done, order(1700000000), id),
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if _, ok := Read(k); !ok {
					b.Fatal("not read")
				}
			}
		})
	}
}
