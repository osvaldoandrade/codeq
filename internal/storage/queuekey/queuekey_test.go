package queuekey

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"strings"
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

var errMissing = errors.New("no such key")

func noBody([]byte) ([]byte, error) { return nil, errMissing }

// bodyOf is a store that holds the body of one task.
func bodyOf(t *testing.T, id string, command domain.Command, tenant string) func([]byte) ([]byte, error) {
	t.Helper()
	body, err := json.Marshal(domain.Task{ID: id, Command: command, TenantID: tenant})
	if err != nil {
		t.Fatal(err)
	}
	return func(k []byte) ([]byte, error) {
		if string(k) != "codeq/tasks/"+id {
			return nil, errMissing
		}
		return body, nil
	}
}

func TestReadTakesAKeyApart(t *testing.T) {
	for _, tc := range []struct {
		key  []byte
		want Entry
	}{
		{key("render", "acme", Pending, "\x07/"+order(42), "t1"), Entry{Command: []byte("render"), Tenant: []byte("acme"), State: domain.QueueStateReady, Priority: 7, Order: 42, ID: []byte("t1")}},
		{key("render", "_", Delayed, order(1700000000), "t1"), Entry{Command: []byte("render"), State: domain.QueueStateDelayed, Order: 1700000000, ID: []byte("t1")}},
		{key("jobs/pending", "pending", Inprog, "", "dlq"), Entry{Command: []byte("jobs/pending"), Tenant: []byte("pending"), State: domain.QueueStateInProgress, ID: []byte("dlq")}},
		{key("pending", "dlq", DLQ, "", "t1"), Entry{Command: []byte("pending"), Tenant: []byte("dlq"), State: domain.QueueStateDLQ, ID: []byte("t1")}},
		{key("jobs/done", "done", Done, order(1700000000), "t1"), Entry{Command: []byte("jobs/done"), Tenant: []byte("done"), State: Finished, Order: 1700000000, ID: []byte("t1")}},
	} {
		got, ok := Read(tc.key, noBody)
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
		"codeq/q//dlq/t1",                              // an empty one
		"codeq/q/render/acme/dlq/",                     // no ID
		"codeq/q/render/acme/pending/t1",               // no priority and no sequence
		"codeq/q/render/acme/pending/\x0a/12345678/",   // no ID
		"codeq/q/render/acme/pending/\x0a/12345678/t1", // no such priority
		"codeq/q/render/acme/pending/\x05-12345678/t1",
		"codeq/q/render/acme/delayed/1234567/t1", // a byte short
		"codeq/q/render/acme/done/12345678/t1",   // no time
	} {
		if e, ok := Read([]byte(k), noBody); ok {
			t.Errorf("%q is read as %+v", k, e)
		}
	}
}

// TestTheTaskDecidesBetweenTwoReadings: a key that two queues could have
// written belongs to the one the task names.
func TestTheTaskDecidesBetweenTwoReadings(t *testing.T) {
	type reading struct {
		command domain.Command
		tenant  string
		state   domain.QueueState
	}
	for name, tc := range map[string]struct {
		key              []byte
		likelier, second reading
	}{
		"a sequence that spells a dead letter": {
			key("Jobs", "eu", Pending, "\x05/acme/dlq/", "t1"),
			reading{"Jobs", "eu", domain.QueueStateReady},
			reading{"Jobs/eu/pending/\x05", "acme", domain.QueueStateDLQ},
		},
		"a sequence that spells a lease": {
			key("jobs", "eu", Pending, "\x05/_/inprog/", "t1"),
			reading{"jobs", "eu", domain.QueueStateReady},
			reading{"jobs/eu/pending/\x05", "", domain.QueueStateInProgress},
		},
		"a score that spells a dead letter is no time": {
			key("jobs", "eu", Delayed, "acme/dlq/", "t1"),
			reading{"jobs/eu/delayed", "acme", domain.QueueStateDLQ},
			reading{"jobs", "eu", domain.QueueStateDelayed},
		},
		"a time that ends like a dead letter": {
			key("jobs", "eu", Delayed, "\x00\x00\x00\x01/dlq/", "t1"),
			reading{"jobs", "eu", domain.QueueStateDelayed},
			reading{"jobs/eu/delayed", "\x00\x00\x00\x01", domain.QueueStateDLQ},
		},
		"a finish that ends like a dead letter": {
			key("jobs", "eu", Done, "\x00\x00\x00\x01/dlq/", "t1"),
			reading{"jobs", "eu", Finished},
			reading{"jobs/eu/done", "\x00\x00\x00\x01", domain.QueueStateDLQ},
		},
	} {
		tc.key = bytes.ToLower(tc.key)
		read := func(get func([]byte) ([]byte, error)) reading {
			e, ok := Read(tc.key, get)
			if !ok {
				t.Fatalf("%s: %q is not read", name, tc.key)
			}
			return reading{domain.Command(e.Command), string(e.Tenant), e.State}
		}
		lower := func(r reading) reading {
			r.command = domain.Command(strings.ToLower(string(r.command)))
			return r
		}
		for _, r := range []reading{tc.likelier, tc.second} {
			if got := read(bodyOf(t, "t1", r.command, r.tenant)); got != lower(r) {
				t.Errorf("%s: the task of %+v is read as %+v", name, r, got)
			}
		}
		broken := func([]byte) ([]byte, error) { return []byte("{"), nil }
		for what, get := range map[string]func([]byte) ([]byte, error){"no body": noBody, "a broken body": broken, "the body of a third queue": bodyOf(t, "t1", "x", "y")} {
			if got := read(get); got != lower(tc.likelier) {
				t.Errorf("%s, %s: read as %+v, want %+v", name, what, got, lower(tc.likelier))
			}
		}
	}
}

// TestReadLeavesTheTaskAlone: every key of the index is read at a start, so a
// key with one reading costs no lookup and no allocation.
func TestReadLeavesTheTaskAlone(t *testing.T) {
	get := func(k []byte) ([]byte, error) {
		t.Errorf("read %q for a key that has one reading", k)
		return nil, errMissing
	}
	for _, k := range [][]byte{
		key("render", "acme", Pending, "\x05/"+order(1), "t1"), key("render", "pending", Pending, "\x05/"+order('/'), "t1"),
		key("jobs/delayed", "acme", Delayed, order(1700000000), "t1"), key("jobs/inprog", "inprog", Inprog, "", "t1"),
		key("jobs/pending/x", "_", DLQ, "", "t1"), key("render", "done", Done, order(1700000000), "t1"),
	} {
		if n := testing.AllocsPerRun(100, func() {
			if _, ok := Read(k, get); !ok {
				t.Fatalf("%q is not read", k)
			}
		}); n != 0 {
			t.Errorf("%q: %v allocations, want none", k, n)
		}
	}
}

// TestBehindEndsAQueueInItsState: every entry of the same queue and state sorts
// before the key, and what an old command has below the same prefix behind it.
func TestBehindEndsAQueueInItsState(t *testing.T) {
	for _, tc := range []struct {
		first, last []byte
		mark        string
	}{
		{key("jobs", "eu", Pending, "\x00/"+order(0), "a"), key("jobs", "eu", Pending, "\x09/"+order(math.MaxUint64), "\xff"), Pending},
		{key("jobs", "_", Delayed, order(0), "a"), key("jobs", "_", Delayed, order(TimeEnd-1), "\xff"), Delayed},
		{key("jobs", "eu", Done, order(0), "a"), key("jobs", "eu", Done, order(TimeEnd-1), "\xff"), Done},
	} {
		first, ok := Read(tc.first, noBody)
		last, also := Read(tc.last, noBody)
		if !ok || !also {
			t.Fatalf("%q or %q is not read", tc.first, tc.last)
		}
		behind := first.Behind()
		if !bytes.Equal(behind, last.Behind()) || bytes.Compare(tc.last, behind) >= 0 {
			t.Errorf("%q and %q end at %q and %q", tc.first, tc.last, behind, last.Behind())
		}
		// A command and a tenant below the same prefix: a name begins with
		// a character that can be seen, or at least with a tab here.
		below := string(tc.first[:bytes.LastIndex(tc.first, []byte(tc.mark))]) + tc.mark
		for _, name := range []string{"\t", "!", "0", "c"} {
			nested := []byte(below + name + "/acme" + DLQ + "t1")
			if tc.mark != Done && name == "\t" {
				continue // a tab is the priority nine
			}
			if e, ok := Read(nested, noBody); !ok || e.State != domain.QueueStateDLQ || bytes.Compare(behind, nested) >= 0 {
				t.Errorf("%q comes before %q, the end of another queue (%+v)", nested, behind, e)
			}
		}
	}
	for _, k := range [][]byte{key("jobs", "eu", Inprog, "", "t1"), key("jobs", "eu", DLQ, "", "t1")} {
		if e, ok := Read(k, noBody); !ok || e.Behind() != nil {
			t.Errorf("%q ends at %q, and names of old commands may lie among such entries", k, e.Behind())
		}
	}
}

// FuzzRead: whatever the bytes are, Read does not fail, and a key it reads is
// the key of the entry it returns.
func FuzzRead(f *testing.F) {
	for _, k := range [][]byte{
		key("render", "acme", Pending, "\x05/"+order(1), "t1"), key("pending", "pending", Pending, "\x00/"+order('/'), "t1"),
		key("jobs/delayed", "acme", Delayed, order(1700000000), "t1"), key("a/b/delayed", "acme", DLQ, "", "t1"),
		key("a/b/pending/\t", "_", Inprog, "", "t1"), []byte("codeq/q/pending/"), []byte("codeq/q//"),
		key("a/done", "done", Done, order(1700000000), "t1"),
	} {
		f.Add(k, "a", "b")
	}
	f.Fuzz(func(t *testing.T, k []byte, command, tenant string) {
		e, ok := Read(k, func([]byte) ([]byte, error) {
			return json.Marshal(domain.Task{Command: domain.Command(command), TenantID: tenant})
		})
		if !ok {
			return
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
				if _, ok := Read(k, noBody); !ok {
					b.Fatal("not read")
				}
			}
		})
	}
}
