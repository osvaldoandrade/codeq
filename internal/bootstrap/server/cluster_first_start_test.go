package server

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/memberaddr"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The log says whom a node waits for, and why, after five seconds and then once a
// minute, however often the node asks.
func TestHowOftenTheLogSaysThatANodeStillAsks(t *testing.T) {
	var logs bytes.Buffer
	rt := &pebbleRuntime{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	rt.asking.Store(&membership.UndecidedError{Silent: []string{topicNodeTwo, topicNodeThree}})
	began := time.Now()
	f := &firstStart{rt: rt, sayAt: began.Add(sayAfter)}
	for passed := time.Duration(0); passed < 3*time.Minute; passed += askInterval {
		f.say(began.Add(passed), map[string]error{topicNodeTwo: errors.New("no such host")})
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d lines within three minutes, want one after 5, 65 and 125 seconds:\n%s", len(lines), logs.String())
	}
	for _, said := range []string{"asks the others whether it was a member before; still without an answer: node-2, node-3", "node-2:no such host", "node-3:it runs without raft.enabled", eventFirstStart} {
		if !strings.Contains(lines[0], said) {
			t.Errorf("the log does not say %q: %s", said, lines[0])
		}
	}
}

// A node that has no address of the others cannot ask them. It starts as it is told,
// and the log says what to do if it was a member before.
func TestANodeWithoutAddressesStartsWithAWarning(t *testing.T) {
	peers := map[string]string{topicNodeOne: "h1:7000", topicNodeTwo: "h2:7000", topicNodeThree: "h3:7000"}
	for name, tc := range map[string]struct {
		addrs   map[string]string
		warning string
		asks    bool
	}{
		"nobody":   {nil, "[node-2 node-3]", false},
		"some":     {map[string]string{topicNodeTwo: "http://h2:8080"}, "[node-3]", true},
		"everyone": {map[string]string{topicNodeTwo: "http://h2:8080", topicNodeThree: "http://h3:8080"}, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			rt := &pebbleRuntime{
				cfg:       &config.Config{Raft: config.RaftConfig{SelfID: topicNodeOne, Peers: peers, PeerHTTPAddrs: tc.addrs}},
				logger:    logger,
				directory: memberaddr.New(func() (map[string]membership.Member, error) { return nil, nil }, tc.addrs, logger),
			}
			rt.warnCannotAsk()
			if warned := strings.Contains(logs.String(), "cannot ask all others"); warned != (tc.warning != "") || !strings.Contains(logs.String(), tc.warning) {
				t.Errorf("the log says %q, want a warning about %q", logs.String(), tc.warning)
			}
			if do, _ := rt.firstStart(nil).Decide(); (do == membership.Undecided) != tc.asks {
				t.Errorf("the node begins with %v, want that it asks: %t", do, tc.asks)
			}
		})
	}
}
