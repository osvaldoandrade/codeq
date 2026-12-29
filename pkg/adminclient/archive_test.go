package adminclient

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

// realBackup returns a backup that the server has written, of two shards. The state of the
// first one has a task of this size.
func realBackup(t *testing.T, size int) []byte {
	t.Helper()
	cluster := clusterversion.State{ID: "7d0c", Version: 3}
	manifest := archive.Manifest{
		CreatedBy: archive.Build{Version: "0.8.0"}, ClusterID: cluster.ID, ClusterVersion: cluster.Version, DataFormatVersion: 1,
		Shards: []archive.Shard{{CapturedAt: time.Now(), AppliedIndex: 7, Term: 1}, {CapturedAt: time.Now()}},
	}
	var out bytes.Buffer
	_, err := archive.Write(&out, manifest, func(shard int, w io.Writer) error {
		state, err := statestream.NewWriter(w)
		if err != nil {
			return err
		}
		if shard == 0 {
			if err := state.Add([]byte(statestream.ClusterKey), cluster.Encode()); err != nil {
				return err
			}
			if err := state.Add([]byte(statestream.Prefix+"tasks/a"), make([]byte, size)); err != nil {
				return err
			}
		}
		return state.End()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// The server has its own reader of backups, for the restore. The client refuses none that
// it accepts, and accepts none that breaks off.
func TestTheServerReadsBackupsToo(t *testing.T) {
	small, large := realBackup(t, 100), realBackup(t, 2*archive.PartSize)
	for _, whole := range [][]byte{small, large} {
		if _, err := archive.Verify(t.Context(), bytes.NewReader(whole)); err != nil {
			t.Fatal(err)
		}
		if err := checkBackup(bytes.NewReader(whole)); err != nil {
			t.Errorf("the client refuses a backup of %d bytes: %v", len(whole), err)
		}
	}
	for n := range small {
		changed := bytes.Clone(small)
		changed[n]++
		for what, content := range map[string][]byte{"cut off after": small[:n], "changed at": changed} {
			_, server := archive.Verify(t.Context(), bytes.NewReader(content))
			client := checkBackup(bytes.NewReader(content))
			if client != nil && server == nil || client == nil && len(content) == n {
				t.Fatalf("a backup that is %s byte %d: the client says %v, and the server %v", what, n, client, server)
			}
		}
	}
}
