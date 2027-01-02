package cluster

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// manifest is the last entry of a backup.
type manifest struct {
	CreatedBy struct {
		Version string `json:"version"`
	} `json:"createdBy"`
	ClusterID         string `json:"clusterId"`
	DataFormatVersion int    `json:"dataFormatVersion"`
	NumShards         int    `json:"numShards"`
	Shards            []struct {
		CapturedAt   time.Time `json:"capturedAt"`
		AppliedIndex uint64    `json:"appliedIndex"`
		Term         uint64    `json:"term"`
		Bytes        int64     `json:"bytes"`
	} `json:"shards"`
}

// CapturedAt returns the time at which the first shard was captured. What was acknowledged
// before it is in the backup.
func (m manifest) CapturedAt() (first time.Time) {
	for i, s := range m.Shards {
		if i == 0 || s.CapturedAt.Before(first) {
			first = s.CapturedAt
		}
	}
	return first
}

// Bytes returns how long the state of all shards is.
func (m manifest) Bytes() (sum int64) {
	for _, s := range m.Shards {
		sum += s.Bytes
	}
	return sum
}

// manifestOf reads the manifest of a backup.
func manifestOf(t *testing.T, path string) (m manifest) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for entries := tar.NewReader(file); ; {
		entry, err := entries.Next()
		if err != nil {
			t.Fatalf("the backup has no manifest: %v", err)
		}
		if entry.Name != "manifest.json" {
			continue
		}
		if err := json.NewDecoder(entries).Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
}

// restored is what came of a restore: the ID of the new cluster, and the backup.
type restored struct {
	ClusterID string
	Backup    manifest
}

var newCluster = regexp.MustCompile(`(?m)^ +cluster +(\S+), a new one; the backup is of cluster (\S+)$`)

// restoreInto writes the backup into the directory of n, which is empty.
func restoreInto(t *testing.T, n *suite.Member, from string) restored {
	t.Helper()
	out, err := restore(t, n.Dir, from)
	if err != nil {
		t.Fatalf("the restore: %v\n%s", err, out)
	}
	said, done := newCluster.FindStringSubmatch(out), restored{Backup: manifestOf(t, from)}
	if said == nil || said[2] != done.Backup.ClusterID {
		t.Fatalf("the restore does not say which cluster this is, and which the backup is of:\n%s", out)
	}
	done.ClusterID = said[1]
	return done
}

// restore runs the command that writes a data directory from a backup.
func restore(t *testing.T, dir, from string) (out string, err error) {
	t.Helper()
	command := exec.CommandContext(t.Context(), node.Binary(t), "restore", "--from", from, "--data-dir", dir)
	command.Env = []string{"GOCOVERDIR=" + t.TempDir()}
	said, err := command.CombinedOutput()
	return string(said), err
}

// verify returns an error unless a backup is whole. A restore checks it first.
func verify(t *testing.T, backup io.Reader) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codeq.tar")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(file, backup)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if out, err := restore(t, filepath.Join(t.TempDir(), "store"), path); err != nil {
		return errors.New(out)
	}
	return nil
}

// content is what a backup holds: its manifest, and a server that has started with it.
type content struct {
	manifest
	t      *testing.T
	opened *suite.Member
}

// readArchive restores a backup into a server of its own.
func readArchive(t *testing.T, backup io.Reader) content {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codeq.tar")
	raw, err := io.ReadAll(backup)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	c := suite.NewCluster(t)
	got := content{manifest: manifestOf(t, path), t: t, opened: c.Nodes[0]}
	restoreInto(t, got.opened, path)
	c.Start(got.opened, withoutRaft(got.NumShards))
	return got
}

// hasTask reports whether the backup has a task.
func (c content) hasTask(id string) bool {
	c.t.Helper()
	status, _ := suite.DoJSON(c.t, context.Background(), "GET", c.opened.URL()+"/v1/codeq/tasks/"+id, "dev-token", nil, nil)
	return status == 200
}
