package adminclient

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// archiveOf returns a backup with these entries.
func archiveOf(entries ...entry) []byte {
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for _, e := range entries {
		header := tar.Header{Typeflag: tar.TypeReg, Name: e.name, Size: int64(len(e.content)), Mode: 0o600, Format: tar.FormatUSTAR}
		if err := w.WriteHeader(&header); err != nil {
			panic(err)
		}
		if _, err := w.Write([]byte(e.content)); err != nil {
			panic(err)
		}
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return out.Bytes()
}

type entry struct{ name, content string }

// someBackup returns a backup of two shards, the first one in two parts, after change has
// had its entries.
func someBackup(change func(entries []entry) []entry) []byte {
	sum := func(state string) map[string]any {
		s := sha256.Sum256([]byte(state))
		return map[string]any{"bytes": len(state), "sha256": hex.EncodeToString(s[:])}
	}
	manifest, err := json.Marshal(map[string]any{
		"formatVersion": 1, "clusterId": "7d0c", "numShards": 2, "shards": []any{sum("the first shard"), sum("the second")},
	})
	if err != nil {
		panic(err)
	}
	entries := []entry{
		{formatEntry, "1\n"},
		{"shard-0.snap.000000", "the first "},
		{"shard-0.snap.000001", "shard"},
		{"shard-1.snap.000000", "the second"},
		{manifestEntry, string(manifest)},
	}
	if change != nil {
		entries = change(entries)
	}
	return archiveOf(entries...)
}

func TestBackup(t *testing.T) {
	whole := someBackup(nil)
	server := &nodes{replies: []reply{{err: errNobody}, noLeader, {late: time.Hour}, {status: http.StatusOK, body: string(whole)}}}
	synctest.Test(t, func(t *testing.T) {
		c := server.client(t, threeNodes)
		var file bytes.Buffer
		began := time.Now()
		if err := c.Backup(t.Context(), &file); err != nil {
			t.Error(err)
		}
		if took := time.Since(began); took < 90*time.Second || took > 92*time.Second {
			t.Errorf("a server that says nothing was left after %v, want 90 seconds", took)
		}
		if !bytes.Equal(file.Bytes(), whole) {
			t.Errorf("the file has %d bytes that are not the %d of the backup", file.Len(), len(whole))
		}
	})
}

// A backup that did not arrive whole is no backup, wherever it ends and whoever has cut it
// off, and also when the connection does not say so.
func TestABackupThatEndsTooEarly(t *testing.T) {
	whole := someBackup(nil)
	for n := range whole {
		if err := checkBackup(bytes.NewReader(whole[:n])); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("it ends after %d bytes", n)) {
			t.Fatalf("the first %d of %d bytes: %v", n, len(whole), err)
		}
	}
	const arrived = 2000
	first := func() io.Reader { return bytes.NewReader(whole[:arrived]) }
	for what, tc := range map[string]struct {
		body io.Reader
		file io.Writer
		is   error
		says string
	}{
		"a proxy ends it":       {first(), io.Discard, nil, "it ends after 2000 bytes"},
		"the connection breaks": {io.MultiReader(first(), iotest.ErrReader(errBroken)), io.Discard, errBroken, "http://"},
		"it breaks at the end":  {io.MultiReader(bytes.NewReader(whole), iotest.ErrReader(errBroken)), io.Discard, errBroken, "http://"},
		"the disk is full":      {first(), fullDisk{}, errFull, ""},
	} {
		server := &nodes{replies: []reply{{status: http.StatusOK, from: tc.body}, {status: http.StatusOK, body: string(whole)}}}
		synctest.Test(t, func(t *testing.T) {
			c := server.client(t, threeNodes)
			err := c.Backup(t.Context(), tc.file)
			if err == nil || tc.is != nil && !errors.Is(err, tc.is) || !strings.Contains(err.Error(), tc.says) || errors.Is(err, domain.ErrOutcomeUnknown) {
				t.Errorf("%s: %v", what, err)
			}
		})
		// The file has a part of the first one.
		if len(server.got) != 1 {
			t.Errorf("%s: %d requests", what, len(server.got))
		}
	}
}

type fullDisk struct{}

var errFull = errors.New("no space left")

func (fullDisk) Write([]byte) (int, error) { return 0, errFull }

func TestWhatIsNoBackup(t *testing.T) {
	replace := func(i int, e entry) func([]entry) []entry {
		return func(entries []entry) []entry { entries[i] = e; return entries }
	}
	without := func(i int) func([]entry) []entry {
		return func(entries []entry) []entry { return slices.Delete(entries, i, i+1) }
	}
	manifest := func(old, with string) func([]entry) []entry {
		return func(entries []entry) []entry {
			last := &entries[len(entries)-1]
			if !strings.Contains(last.content, old) {
				t.Fatalf("the manifest has no %s: %s", old, last.content)
			}
			last.content = strings.Replace(last.content, old, with, 1)
			return entries
		}
	}
	for what, tc := range map[string]struct {
		content []byte
		says    string
	}{
		"a text":                         {[]byte(strings.Repeat("<html>", 200)), "invalid tar header"},
		"another archive":                {archiveOf(entry{"a", "b"}), `it begins with "a"`},
		"a later format":                 {someBackup(replace(0, entry{formatEntry, "2\n"})), `the format "2"`},
		"a format that is long":          {someBackup(replace(0, entry{formatEntry, strings.Repeat("1", 100)})), "the format"},
		"a part is missing":              {someBackup(without(1)), `"shard-0.snap.000001" in the place of "shard-0.snap.000000"`},
		"the last part is missing":       {someBackup(without(2)), "shard 0"},
		"a shard is missing":             {someBackup(without(3)), "it has 1 of 2 shards"},
		"another entry":                  {someBackup(replace(3, entry{"notes", "x"})), `"notes" in the place of "shard-1.snap.000000"`},
		"the manifest is missing":        {someBackup(without(4)), "it ends after"},
		"something after the manifest":   {someBackup(func(e []entry) []entry { return append(e, entry{"more", "x"}) }), `"more" follows its manifest`},
		"a manifest that cannot be read": {someBackup(replace(4, entry{manifestEntry, "{"})), "its manifest cannot be read"},
		"another content":                {someBackup(replace(3, entry{"shard-1.snap.000000", "the zecond"})), "shard 1"},
		"another length":                 {someBackup(manifest(`"bytes":10`, `"bytes":11`)), "shard 1"},
		"fewer shards":                   {someBackup(manifest(`"numShards":2`, `"numShards":1`)), "it has 2 of 1 shards"},
	} {
		if err := checkBackup(bytes.NewReader(tc.content)); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want %s", what, err, tc.says)
		}
	}
	if err := checkBackup(bytes.NewReader(someBackup(nil))); err != nil {
		t.Errorf("a backup: %v", err)
	}
}

// A backup of which a byte was changed is refused, or the state in it is as it was.
func TestAChangedByte(t *testing.T) {
	whole := someBackup(nil)
	want := statesIn(whole)
	for i := range whole {
		changed := bytes.Clone(whole)
		changed[i] ^= 0x01
		if err := checkBackup(bytes.NewReader(changed)); err == nil && !slices.Equal(statesIn(changed), want) {
			t.Fatalf("nobody notices that the byte %d was changed", i)
		}
	}
}

// statesIn returns the entries of an archive with the state of a shard in them.
func statesIn(content []byte) []entry {
	var states []entry
	for archive := tar.NewReader(bytes.NewReader(content)); ; {
		header, err := archive.Next()
		if err != nil {
			return states
		}
		state, _ := io.ReadAll(archive)
		if strings.HasPrefix(header.Name, "shard-") {
			states = append(states, entry{header.Name, string(state)})
		}
	}
}

// The refusal because of the leaders says who they are, so that the caller can choose one.
func TestABackupIsRefused(t *testing.T) {
	const leaders = `"leaders":[{"shard":0,"nodeId":"n-1"},{"shard":1,"nodeId":"n-3"}]`
	for what, tc := range map[string]struct {
		code, more string
		leaders    []ShardLeader
	}{
		"several nodes lead":      {"leadership_split", "," + leaders, []ShardLeader{{0, "n-1"}, {1, "n-3"}}},
		"nobody says who":         {"leadership_split", "", nil},
		"the list is of no use":   {"leadership_split", `,"leaders":[]`, nil},
		"the list is another one": {"leadership_split", `,"leaders":"n-1"`, nil},
		"another reason":          {"backup_in_progress", "," + leaders, nil},
	} {
		server := &nodes{replies: []reply{{status: http.StatusConflict, body: `{"error":"` + tc.code + `","message":"because"` + tc.more + `}`}}}
		synctest.Test(t, func(t *testing.T) {
			c := server.client(t, threeNodes)
			var file bytes.Buffer
			err := c.Backup(t.Context(), &file)
			var refused *domain.Error
			if !errors.As(err, &refused) || refused.Code != tc.code || err.Error() != "adminclient: "+tc.code+": because" || file.Len() != 0 || len(server.got) != 1 {
				t.Errorf("%s: %v and %d bytes after %d requests", what, err, file.Len(), len(server.got))
			}
			var split *LeadershipSplitError
			if errors.As(err, &split) != (tc.leaders != nil) || split != nil && !slices.Equal(split.Leaders, tc.leaders) {
				t.Errorf("%s: the leaders are %+v, want %v", what, split, tc.leaders)
			}
		})
	}
}
