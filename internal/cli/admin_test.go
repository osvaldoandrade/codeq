package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
)

// aBackup returns a backup of a cluster with two shards.
func aBackup(t *testing.T) []byte {
	t.Helper()
	cluster := clusterversion.State{ID: "3f0c1a52-cluster", Version: 1}
	m := archive.Manifest{
		CreatedBy: archive.Build{Version: "0.8.0", Commit: "abc1234"},
		ClusterID: cluster.ID, ClusterVersion: cluster.Version, DataFormatVersion: 1,
		Shards: []archive.Shard{{CapturedAt: time.Date(2026, 12, 25, 18, 30, 0, 0, time.UTC)}, {}},
	}
	var backup bytes.Buffer
	if _, err := archive.Write(&backup, m, func(shard int, w io.Writer) error {
		stream, err := statestream.NewWriter(w)
		if err != nil {
			return err
		}
		if shard == 0 {
			if err := stream.Add([]byte(statestream.ClusterKey), cluster.Encode()); err != nil {
				return err
			}
		}
		if err := stream.Add([]byte(statestream.Prefix+"results/r"), make([]byte, 1<<20)); err != nil {
			return err
		}
		return stream.End()
	}); err != nil {
		t.Fatal(err)
	}
	return backup.Bytes()
}

// backupServer answers every request for a backup with answer.
func backupServer(t *testing.T, answer http.HandlerFunc) (url string, asked *atomic.Int64) {
	t.Helper()
	asked = &atomic.Int64{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/codeq/admin/cluster/backup" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("asked %s %s as %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL, asked
}

func sends(content []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(content) }
}

// adminBackup runs codeq admin backup and returns what it prints.
func adminBackup(ctx context.Context, t *testing.T, url string, args ...string) (out, messages string, err error) {
	t.Helper()
	withoutSettings(t)
	root, _ := newRootCmd()
	root.SetArgs(append([]string{"admin", "backup", "--base-url", url, "--producer-token", "tok"}, args...))
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err = root.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

// files returns the names in dir with what the files hold.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, e := range entries {
		content, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		found[e.Name()] = string(content)
	}
	return found
}

// requireFiles compares names and content, and says no more than the lengths: a
// backup is long.
func requireFiles(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	got := files(t, dir)
	for name, content := range got {
		if expected, ok := want[name]; !ok || expected != content {
			t.Errorf("%s has %d bytes, want %d (expected at all: %v)", name, len(content), len(expected), ok)
		}
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is missing", name)
		}
	}
}

func TestABackupIsSavedForItsOwnerAlone(t *testing.T) {
	backup := aBackup(t)
	url, _ := backupServer(t, sends(backup))
	dir := t.TempDir()
	path := filepath.Join(dir, "codeq.tar")
	out, _, err := adminBackup(t.Context(), t, url, "-o", path)
	if err != nil {
		t.Fatal(err)
	}
	requireFiles(t, dir, map[string]string{"codeq.tar": string(backup)})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode() != 0o600 {
		t.Errorf("the backup has the mode %v", info.Mode())
	}
	for _, said := range []string{path, "3f0c1a52-cluster", "2026-12-25T18:30:00Z", "0.8.0 (abc1234)", "2.0 MiB", "protect it"} {
		if !strings.Contains(out, said) {
			t.Errorf("the command does not say %q:\n%s", said, out)
		}
	}
}

func TestAnExistingFileStaysUnlessItIsForced(t *testing.T) {
	backup := aBackup(t)
	url, asked := backupServer(t, sends(backup))
	dir := t.TempDir()
	path := filepath.Join(dir, "codeq.tar")
	if err := os.WriteFile(path, []byte("older"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := adminBackup(t.Context(), t, url, "-o", path); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("the command ended with %v", err)
	}
	requireFiles(t, dir, map[string]string{"codeq.tar": "older"})
	if asked.Load() != 0 {
		t.Fatal("the server was asked for a backup that has no place")
	}
	if _, _, err := adminBackup(t.Context(), t, url, "-o", path, "--force"); err != nil {
		t.Fatal(err)
	}
	requireFiles(t, dir, map[string]string{"codeq.tar": string(backup)})
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode() != 0o600 {
		t.Fatalf("the file that was replaced left its mode behind: %v, %v", info.Mode(), err)
	}

	// Force is for files. A name that means something else keeps its meaning.
	if _, _, err := adminBackup(t.Context(), t, url, "-o", dir, "--force"); err == nil {
		t.Fatal("a directory was replaced")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if _, _, err := adminBackup(t.Context(), t, url, "-o", link, "--force"); err == nil {
		t.Fatal("a link was replaced")
	}
}

// What is not a whole backup gets no name, and does not replace one that is.
func TestNothingRemainsOfABackupThatFails(t *testing.T) {
	backup := aBackup(t)
	damaged := bytes.Clone(backup)
	damaged[len(damaged)/2] ^= 1
	shapeless := bytes.Replace(backup, []byte("CDQS"), []byte("SQDC"), 1) // the beginning of a state
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		says   string
		// passedOn is what it says about a backup that goes to the standard output, if that
		// is something else.
		passedOn string
	}{
		"the connection breaks": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(backup[:len(backup)/2])
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}, "1.0 MiB had arrived. If the node has ended the backup, its log says why under codeq_backup_failed.", ""},
		"the archive has no end": {sends(backup[:len(backup)/2]), "this is no whole backup: it ends after", ""},
		"a bit has changed":      {sends(damaged), "this is no whole backup: the state of shard 1 is not the one in its manifest", "the backup is damaged"},
		"the state has no form":  {sends(shapeless), "this is no whole backup: the state of shard 0 is not the one in its manifest", "the state of shard 0 cannot be read"},
		"it is something else":   {sends(bytes.Repeat([]byte("<html>"), 1000)), "this is no whole backup: archive/tar: invalid tar header", "this is not a backup of codeQ"},
		"another backup runs": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"backup_in_progress","message":"one at a time"}`)
		}, "backup_in_progress: one at a time (HTTP 409)", ""},
		"several nodes lead": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"leadership_split","message":"n","leaders":[{"shard":0,"nodeId":"node-2"},{"shard":1,"nodeId":"node-1"}]}`)
		}, "leadership_split: n (HTTP 409)\ncodeq cluster transfer node-2 makes one node lead them all.", ""},
		"a proxy answers": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "no upstream")
		}, "answered 502 Bad Gateway without an error of codeQ", ""},
	} {
		t.Run(name, func(t *testing.T) {
			url, _ := backupServer(t, tc.answer)
			dir := t.TempDir()
			path := filepath.Join(dir, "codeq.tar")
			if _, _, err := adminBackup(t.Context(), t, url, "-o", path); err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the command ended with %v, want something about %q", err, tc.says)
			}
			requireFiles(t, dir, nil)
			if err := os.WriteFile(path, []byte("older"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := adminBackup(t.Context(), t, url, "-o", path, "--force"); err == nil {
				t.Error("the command succeeded")
			}
			requireFiles(t, dir, map[string]string{"codeq.tar": "older"})
			if out, _, err := adminBackup(t.Context(), t, url, "-o", "-"); err == nil || !strings.Contains(err.Error(), firstNonEmpty(tc.passedOn, tc.says)) {
				t.Errorf("to the standard output, after %d bytes, the command ended with %v", len(out), err)
			}
		})
	}
}

func TestAnInterruptedBackupLeavesNothing(t *testing.T) {
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	backup := aBackup(t)
	url, _ := backupServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(backup[:len(backup)/2])
		_ = http.NewResponseController(w).Flush()
		interrupt()
		<-r.Context().Done()
	})
	dir := t.TempDir()
	if _, _, err := adminBackup(ctx, t, url, "-o", filepath.Join(dir, "codeq.tar")); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "codeq_backup_failed") {
		t.Fatalf("the command ended with %v", err)
	}
	requireFiles(t, dir, nil)
}

// A server that is gone without a word, or behind a network that is, must not
// keep the command for ever, and neither must a cluster without a leader.
func TestTheCommandDoesNotWaitForEver(t *testing.T) {
	withoutSettings(t)
	backup := string(aBackup(t))
	for name, tc := range map[string]struct {
		replies []reply
		within  time.Duration
		says    string // nothing when the backup arrives
	}{
		"the server does not answer": {replies(t, "10m 200 {}"), backupBegins, "not begun within 2m0s; the last try: http://localhost:8080: no answer in time"},
		"the backup stops":           {[]reply{{status: http.StatusOK, body: backup, pause: time.Hour}}, 90 * time.Second, "http://localhost:8080: no answer in time\n1.0 MiB had arrived."},
		"no node leads":              {replies(t, "503 "+noLeader), backupBegins, "not begun within 2m0s; the last try: leader_unavailable: group 1 has no leader now"},
		"the server is slow":         {[]reply{{status: http.StatusOK, body: backup, late: 80 * time.Second, pause: 80 * time.Second}}, 160 * time.Second, ""},
	} {
		dir := t.TempDir()
		for _, output := range []string{filepath.Join(dir, "codeq.tar"), "-"} {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				done := shell{node: &node{replies: tc.replies}}.run(t, []string{"admin", "backup", "-o", output})
				if took := time.Since(began); (done.status == 0) != (tc.says == "") || took != tc.within || !strings.Contains(done.stderr, tc.says) {
					t.Errorf("%s: codeq admin backup -o %s ended with %d after %v and said\n%s", name, output, done.status, took, done.stderr)
				}
			})
		}
		if tc.says != "" {
			requireFiles(t, dir, nil)
		}
	}
}

// fullDisk is an output with room for so many bytes.
type fullDisk struct{ room int }

func (d *fullDisk) Write(p []byte) (int, error) {
	if d.room -= len(p); d.room < 0 {
		return 0, syscall.ENOSPC
	}
	return len(p), nil
}

// Nobody has to look at the log of a node for what is wrong on this side.
func TestABackupThatFindsNoRoom(t *testing.T) {
	withoutSettings(t)
	url, _ := backupServer(t, sends(aBackup(t)))
	root, _ := newRootCmd()
	root.SetArgs([]string{"admin", "backup", "-o", "-", "--base-url", url, "--producer-token", "tok"})
	root.SetOut(&fullDisk{room: 1 << 20})
	if err := root.Execute(); err == nil || err.Error() != syscall.ENOSPC.Error() {
		t.Errorf("the command ended with %v", err)
	}
}

// The backup takes the same connection as the answers to the other commands.
func TestABackupFromAServerWithTLS(t *testing.T) {
	ca, dir, backup := pki.NewCA(t, "codeq"), t.TempDir(), aBackup(t)
	operator := pki.Write(t, t.TempDir(), ca.Issue(t, "operator"), ca)
	url := tlsServer(t, ca, tls.RequireAndVerifyClientCert, sends(backup)).URL
	path := filepath.Join(dir, "codeq.tar")
	if _, _, err := adminBackup(t.Context(), t, url, "-o", path, "--ca-cert", operator.CA); err == nil || !strings.Contains(err.Error(), "certificate required") {
		t.Errorf("without a certificate the command ended with %v", err)
	}
	requireFiles(t, dir, nil)
	if _, _, err := adminBackup(t.Context(), t, url, "-o", path, "--ca-cert", operator.CA, "--client-cert", operator.Cert, "--client-key", operator.Key); err != nil {
		t.Fatal(err)
	}
	requireFiles(t, dir, map[string]string{"codeq.tar": string(backup)})
}

// When somebody takes the name while the backup arrives, hours of work are not
// thrown away.
func TestAWholeBackupStaysWhenItsNameIsTaken(t *testing.T) {
	backup := aBackup(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "codeq.tar")
	url, _ := backupServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if err := os.WriteFile(path, []byte("of somebody else"), 0o600); err != nil {
			t.Error(err)
		}
		_, _ = w.Write(backup)
	})
	_, _, err := adminBackup(t.Context(), t, url, "-o", path)
	if err == nil || !strings.Contains(err.Error(), "stays in "+path+".incomplete-") {
		t.Fatalf("the command ended with %v", err)
	}
	found := files(t, dir)
	if len(found) != 2 || found["codeq.tar"] != "of somebody else" {
		t.Fatalf("the directory has %d files", len(found))
	}
	delete(found, "codeq.tar")
	for name, content := range found {
		if content != string(backup) {
			t.Errorf("%s is not the backup", name)
		}
	}
}

func TestABackupGoesToTheStandardOutput(t *testing.T) {
	backup := aBackup(t)
	url, _ := backupServer(t, sends(backup))
	out, messages, err := adminBackup(t.Context(), t, url, "-o", "-")
	if err != nil {
		t.Fatal(err)
	}
	if out != string(backup) {
		t.Errorf("the output has %d bytes and the backup %d", len(out), len(backup))
	}
	if !strings.Contains(messages, "3f0c1a52-cluster") {
		t.Errorf("the messages are\n%s", messages)
	}
}

func TestVerifyChecksAFileWithoutAServer(t *testing.T) {
	backup := aBackup(t)
	url, asked := backupServer(t, sends(nil))
	path := filepath.Join(t.TempDir(), "codeq.tar")
	if _, _, err := adminBackup(t.Context(), t, url, "--verify", path); err == nil {
		t.Error("a file that does not exist is a backup")
	}
	for _, tc := range []struct {
		content []byte
		whole   bool
	}{{backup, true}, {backup[:len(backup)-1], false}, {nil, false}} {
		if err := os.WriteFile(path, tc.content, 0o600); err != nil {
			t.Fatal(err)
		}
		out, _, err := adminBackup(t.Context(), t, url, "--verify", path)
		if (err == nil) != tc.whole || strings.Contains(out, "The backup is whole") != tc.whole {
			t.Errorf("%d of %d bytes: %v, %q", len(tc.content), len(backup), err, out)
		}
	}
	if asked.Load() != 0 {
		t.Error("the server was asked")
	}
}

func TestTheFlagsOfTheBackupExcludeEachOther(t *testing.T) {
	for _, args := range [][]string{{}, {"--force"}, {"-o", "a", "--verify", "b"}, {"--force", "--verify", "b"}, {"-o", "a", "more"}} {
		if _, _, err := adminBackup(t.Context(), t, "http://localhost:1", args...); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if _, err := os.Stat("a"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file was created: %v", err)
	}
}

func TestByteSize(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB", 5 << 30: "5.0 GiB", 1 << 62: "4.0 EiB"} {
		if got := byteSize(n); got != want {
			t.Errorf("byteSize(%d) = %q, want %q", n, got, want)
		}
	}
}
