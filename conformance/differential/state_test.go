package differential

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"maps"
	"strings"
	"testing"
)

func TestReadKey(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"codeq/tasks/" + idA: `tasks task="` + idA + `"`,
		"codeq/q/render/a/pending/\x05/" + number8(7) + "/" + idA:                                  `q command="render" tenant="a" state="pending" priority="5" sequence=7 task="` + idA + `"`,
		"codeq/q/render/a/delayed/" + number8(1_798_192_821) + "/" + idA:                           `q command="render" tenant="a" state="delayed" at=2026-12-25T10:00:21Z task="` + idA + `"`,
		"codeq/q/render/a/inprog/" + idA:                                                           `q command="render" tenant="a" state="inprog" task="` + idA + `"`,
		"codeq/admin/topics/a.render":                                                              `admin catalog="topics" name="a.render"`,
		"codeq/admin/audit/a/" + number8(1_798_192_821_000_000_001) + "/x":                         `admin/audit tenant="a" at=2026-12-25T10:00:21.000000001Z record="x"`,
		"codeq/absolute-refs/t/" + base64.RawURLEncoding.EncodeToString([]byte("codeq/results/t")): `absolute-refs to results task="t" task="t"`,
		// What does not fit is compared byte for byte.
		"codeq/q/render/a/pending/short": `other key="codeq/q/render/a/pending/short"`,
		"codeq/new-kind/x":               `other key="codeq/new-kind/x"`,
		"elsewhere":                      `other key="elsewhere"`,
	} {
		if got := readKey(raw).String(); got != want {
			t.Errorf("%q is read as\n%s, want\n%s", raw, got, want)
		}
	}
}

// stream writes entries as a backup has them.
func stream(entries ...string) []byte {
	out := []byte("CDQS\x00\x00\x00\x01")
	for i, text := range entries {
		if i%2 == 0 {
			out = append(out, 1)
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(text)))
		out = append(out, text...)
	}
	return append(out, 0)
}

func archived(t *testing.T, files ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for i := 0; i < len(files); i += 2 {
		if err := w.WriteHeader(&tar.Header{Name: files[i], Mode: 0o600, Size: int64(len(files[i+1]))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(files[i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestReadBackup(t *testing.T) {
	t.Parallel()
	whole := string(stream("a", "1", "b", ""))
	d, err := readBackup(archived(t, "codeq-backup", "x", "shard-0.snap.000000", whole[:12], "shard-0.snap.000001", whole[12:], "shard-1.snap.000000", string(stream("b", "2")), "manifest.json", "{}"))
	if err != nil || len(d) != 3 || d[address{0, "a"}] != "1" || d[address{1, "b"}] != "2" {
		t.Errorf("the backup is read as %v, %v", d, err)
	}
	for name, archive := range map[string][]byte{
		"it ends before its manifest":   archived(t, "shard-0.snap.000000", whole),
		"the stream has another head":   archived(t, "shard-0.snap.000000", "what?"+whole, "manifest.json", "{}"),
		"the stream has no end":         archived(t, "shard-0.snap.000000", whole[:len(whole)-1], "manifest.json", "{}"),
		"the stream ends within an ent": archived(t, "shard-0.snap.000000", whole[:12], "manifest.json", "{}"),
	} {
		if _, err := readBackup(archive); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("the error is %v, want %q", err, name)
		}
	}
}

func TestSorted(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		`{"metadata":{"b":"1","a":"}"},"x":{"b":1,"a":2}}`:      `{"metadata":{"a":"}","b":"1"},"x":{"b":1,"a":2}}`,
		`{"result":{"z":[{"c":1,"b":[2,1]}],"a:b":{"d":1.50}}}`: `{"result":{"a:b":{"d":1.50},"z":[{"b":[2,1],"c":1}]}}`,
		`{"result":null,"payload":"{\"b\":1,\"a\":2}"}`:         `{"result":null,"payload":"{\"b\":1,\"a\":2}"}`,
		"COMPLETED":        "COMPLETED",
		`{"b": 1, "a": 2}`: `{"b": 1, "a": 2}`,
		"":                 "",
	} {
		if got := sorted(value); got != want {
			t.Errorf("%s becomes\n%s, want\n%s", value, got, want)
		}
	}
}

func TestStates(t *testing.T) {
	t.Parallel()
	base := dump{{0, "codeq/admin/topics/a.render"}: `{"v":1}`, {0, "codeq/tasks/old"}: "{}"}
	changedIn := func(shard int, entries ...string) dump {
		d := maps.Clone(base)
		for i := 0; i < len(entries); i += 2 {
			d[address{shard, entries[i]}] = entries[i+1]
		}
		return d
	}
	changed := func(entries ...string) dump { return changedIn(0, entries...) }
	stored := func(id, command, more string) string {
		return `{"id":"` + id + `","command":"` + command + `","payload":"1"` + more + `,"createdAt":"` + instant + `.5Z"}`
	}
	task := func(id, command, more string) []string {
		return []string{"codeq/tasks/" + id, stored(id, command, more), "codeq/q/" + command + "/a/pending/\x00/" + number8(7) + "/" + id, ""}
	}
	gone := changed()
	delete(gone, address{0, "codeq/tasks/old"})
	for _, test := range []struct {
		name  string
		a, b  dump
		class string
	}{
		{"nothing", changed(), changed(), ""},
		{"a task that no answer has named", changed(task(idA, "render", "")...), changed(task(idB, "render", "")...), ""},
		{"a field left out", changed(task(idA, "render", `,"priority":5`)...), changed(task(idB, "render", "")...), "value of tasks"},
		{"no entry in the index", changed(task(idA, "render", "")...), changed(task(idB, "render", "")[:2]...), "only the reference changed q"},
		{"another shard", changed(task("job", "render", "")...), changedIn(1, task("job", "render", "")...), "only the reference changed q"},
		{"an entry too many", changed(), changed("codeq/new-kind/x", "1"), "only the server under test changed other"},
		{"a task that is still there", gone, changed(), "only the reference changed tasks"},
		{"what another test has changed", changed("codeq/admin/topics/a.render", `{"v":2}`), changed(), "only the reference changed admin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			class := ""
			if found := matching(t, 0).states([2][]*entry{test.a.since(base), test.b.since(base)}); len(found) > 0 {
				class = found[0].class
			}
			if class != test.class {
				t.Errorf("the class is %q, want %q", class, test.class)
			}
		})
	}
}
