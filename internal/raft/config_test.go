package raft

import (
	"context"
	"strings"
	"testing"
)

func TestConfigValidateReportsWhatRaftRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		cfg  Config
		want string
	}{
		"defaults":                      {Config{SelfID: "a"}, ""},
		"fast but consistent":           {Config{SelfID: "a", HeartbeatMS: 50, ElectionMS: 50, LeaderLeaseMS: 50, CommitMS: 10}, ""},
		"no id":                         {Config{}, "LocalID"},
		"a lease beyond the heartbeat":  {Config{SelfID: "a", HeartbeatMS: 250}, "LeaderLeaseTimeout"},
		"an election below a heartbeat": {Config{SelfID: "a", ElectionMS: 100}, "ElectionTimeout"},
		"a heartbeat of a millisecond":  {Config{SelfID: "a", HeartbeatMS: 1}, "HeartbeatTimeout"},
	} {
		err := c.cfg.Validate()
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error about %q", name, err, c.want)
		}
	}
}

// Validate is only worth something if Open agrees with it.
func TestOpenRefusesWhatConfigValidateReports(t *testing.T) {
	cfg := Config{Path: t.TempDir(), SelfID: "a", BindAddr: "127.0.0.1:0", HeartbeatMS: 250}
	reported := cfg.Validate()
	db, err := Open(context.Background(), cfg)
	if err == nil {
		_ = db.Close()
		t.Fatal("Open accepted a configuration that Validate refuses")
	}
	if reported == nil || !strings.Contains(err.Error(), reported.Error()) {
		t.Errorf("Open = %v, want the error of Validate: %v", err, reported)
	}
}
