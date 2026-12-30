package raft

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// logged is where a group logs in a test: one JSON object for each line.
type logged struct {
	mu    sync.Mutex
	lines []string
}

func (l *logged) Write(line []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, strings.TrimSpace(string(line)))
	return len(line), nil
}

func (l *logged) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

// logger returns a logger for the lines at level and above, without their times.
func (l *logged) logger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{Level: level, ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}})).With("shard", 3)
}

func TestRaftLinesKeepTheirLevelAndTheirValues(t *testing.T) {
	var out logged
	raft := raftLogger(out.logger(slog.LevelDebug))
	raft.Trace("is below debug")
	raft.With("id", "7-42").Named("snapshot").Debug("votes", "needed", 2)
	raft.Info("entering follower state", "follower", hraft.Follower, "leader-id", hraft.ServerID("n1"))
	raft.Warn("failed to contact", "peer", hraft.Server{ID: "n2", Address: "10.0.0.2:7000"}, "time", 2*time.Millisecond)
	raft.Error("initial configuration", "error", io.ErrUnexpectedEOF, "servers", hclog.Fmt("%+v", []string{"n1", "n2"}))
	want := []string{
		`{"level":"DEBUG","msg":"raft: votes","shard":3,"id":"7-42","needed":2}`,
		`{"level":"INFO","msg":"raft: entering follower state","shard":3,"follower":"Follower","leader-id":"n1"}`,
		`{"level":"WARN","msg":"raft: failed to contact","shard":3,"peer":"{Suffrage:Voter ID:n2 Address:10.0.0.2:7000}","raft-time":2000000}`,
		`{"level":"ERROR","msg":"raft: initial configuration","shard":3,"error":"unexpected EOF","servers":"[n1 n2]"}`,
	}
	if got := out.all(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("logged:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The lines of hashicorp/raft about the group, its snapshots and its connections all
// go to the logger of the group, which leaves out those below its level.
func TestAGroupLogsToItsLogger(t *testing.T) {
	for level, wants := range map[slog.Level][]string{
		slog.LevelInfo:  {"raft: entering leader state", "raft: starting snapshot up to", "raft: creating new snapshot", "raft: failed to decode incoming command"},
		slog.LevelError: {"raft: failed to decode incoming command"},
	} {
		var out logged
		db, err := Open(context.Background(), Config{
			Path: t.TempDir(), SelfID: "n1", BindAddr: "127.0.0.1:0", Bootstrap: true,
			HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 5, Logger: out.logger(level),
		})
		if err != nil {
			t.Fatal(err)
		}
		wait.Until(t, wait.DefaultTimeout, "a leader", db.IsLeader)
		conn, err := net.Dial("tcp", string(db.trans.LocalAddr()))
		if err != nil {
			t.Fatal(err)
		}
		_, sent := conn.Write(append(greeting(nil, Config{}).own(), 99)) // the greeting, and no command of the protocol
		if err := errors.Join(db.Set([]byte("codeq/a"), nil), db.raft.Snapshot().Error(), sent, conn.Close()); err != nil {
			t.Error(err)
		}
		wait.Until(t, wait.DefaultTimeout, "a line about the connection", func() bool {
			return strings.Contains(strings.Join(out.all(), "\n"), "incoming command")
		})
		if err := db.Close(); err != nil {
			t.Error(err)
		}
		found := make(map[string]bool)
		for _, line := range out.all() {
			var r struct {
				Level slog.Level
				Msg   string
				Shard int
			}
			if err := json.Unmarshal([]byte(line), &r); err != nil || r.Shard != 3 || r.Level < level {
				t.Errorf("at the level %s: %s, %v", level, line, err)
			}
			found[r.Msg] = true
		}
		for _, want := range wants {
			if !found[want] {
				t.Errorf("at the level %s there is no line %q in\n%s", level, want, strings.Join(out.all(), "\n"))
			}
		}
	}
}
