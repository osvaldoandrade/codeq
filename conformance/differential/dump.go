package differential

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// dump is every key of a store with its value.
type dump map[string]string

// readBackup reads the state out of a backup: a tar archive that has the stream of each
// shard in parts, one behind the other (internal/archive, internal/storage/statestream).
func readBackup(archive []byte) (dump, error) {
	parts := tar.NewReader(bytes.NewReader(archive))
	streams := map[string]*bytes.Buffer{}
	whole := false
	for {
		entry, err := parts.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read a backup: %w", err)
		}
		whole = entry.Name == "manifest.json" // the last one, and proof that nothing is missing
		shard, _, isShard := strings.Cut(entry.Name, ".snap.")
		if !isShard {
			continue
		}
		if streams[shard] == nil {
			streams[shard] = &bytes.Buffer{}
		}
		// #nosec G110 -- the server of this test has written the archive, which is not compressed.
		if _, err := io.Copy(streams[shard], parts); err != nil {
			return nil, fmt.Errorf("read a backup: %w", err)
		}
	}
	if !whole {
		return nil, errors.New("read a backup: it ends before its manifest")
	}
	d := dump{}
	for shard, stream := range streams {
		if err := d.add(stream.Bytes()); err != nil {
			return nil, fmt.Errorf("read a backup: %s: %w", shard, err)
		}
	}
	return d, nil
}

// add reads the stream of a shard: a head of eight bytes, and then for every entry a one,
// the length of the key, the key, the length of the value and the value. A zero ends it.
func (d dump) add(stream []byte) error {
	const head = "CDQS\x00\x00\x00\x01"
	rest, fits := bytes.CutPrefix(stream, []byte(head))
	if !fits {
		return errors.New("the stream has another head")
	}
	field := func() (string, bool) {
		if len(rest) < 4 {
			return "", false
		}
		length := uint64(binary.BigEndian.Uint32(rest))
		if uint64(len(rest)) < 4+length {
			return "", false
		}
		text := string(rest[4 : 4+length])
		rest = rest[4+length:]
		return text, true
	}
	for len(rest) > 0 && rest[0] == 1 {
		rest = rest[1:]
		name, hasKey := field()
		value, hasValue := field()
		if !hasKey || !hasValue {
			return errors.New("the stream ends within an entry")
		}
		d[name] = value
	}
	if len(rest) != 1 || rest[0] != 0 {
		return errors.New("the stream has no end")
	}
	return nil
}

// dump takes a backup of a server and reads it.
func (s *server) dump(token string) (dump, error) {
	a := s.send(s.tb.Context(), &request{
		method: http.MethodPost, path: base + "/admin/cluster/backup", header: http.Header{authorization: {token}},
	})
	if a.failure != nil || a.status != http.StatusOK {
		return nil, fmt.Errorf("the server %v gives no backup: %v", s.side, a)
	}
	return readBackup(a.body)
}

// entry is an entry of a store that a run has written or taken away.
type entry struct {
	key   *key
	value string
	gone  bool
}

func (e *entry) String() string {
	if e.gone {
		return e.key.String() + " is gone"
	}
	return fmt.Sprintf("%v = %s", e.key, short(printable(e.value), 1200))
}

// printable shows a value that is no text as a Go string.
func printable(value string) string {
	if strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r == '�' }) {
		return fmt.Sprintf("%q", value)
	}
	return value
}

// since returns what has changed from an earlier dump of the same server to this one.
// Nothing has to say which entries belong to a run: whatever a run touches is compared,
// also an entry of somebody else, and a key of a kind that nobody here knows.
func (d dump) since(before dump) []*entry {
	var changed []*entry
	for name, value := range d {
		if old, had := before[name]; !had || old != value {
			changed = append(changed, &entry{key: readKey(name), value: value})
		}
	}
	for name := range before {
		if _, has := d[name]; !has {
			changed = append(changed, &entry{key: readKey(name), gone: true})
		}
	}
	kept := changed[:0]
	for _, e := range changed {
		if !ofTheBackup(e.key) {
			kept = append(kept, e)
		}
	}
	return kept
}

// ofTheBackup reports whether an entry is there only because this test took a backup: its
// audit record, which says how long the archive was.
func ofTheBackup(k *key) bool {
	return k.kind == "admin/audit" && k.parts[0].text == operatorTenant
}
