package adminclient

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestNewRefuses(t *testing.T) {
	own := &tls.Config{MinVersion: tls.VersionTLS12}
	source := func(context.Context, string) (string, error) { return "t", nil }
	for what, cfg := range map[string]Config{
		"no address":                   {Token: "t"},
		"addresses without a node":     {HTTPBaseURL: " , ", Token: "t"},
		"no token":                     {HTTPBaseURL: "https://codeq"},
		"an empty token":               {HTTPBaseURL: "https://codeq", Token: " \n"},
		"two tokens":                   {HTTPBaseURL: "https://codeq", Token: "t", TokenSource: source},
		"an address in place of a URL": {HTTPBaseURL: "codeq:8080", Token: "t"},
		"the path of the API":          {HTTPBaseURL: "https://codeq/v1/codeq", Token: "t"},
		"TLS to an http URL":           {HTTPBaseURL: "http://codeq", Token: "t", TLS: own},
		"plaintext to an https URL":    {HTTPBaseURL: "https://codeq", Token: "t", Insecure: true},
		"two settings of TLS":          {HTTPBaseURL: "https://codeq", Token: "t", TLS: own, HTTPTransport: http.DefaultTransport},
	} {
		c, err := New(cfg)
		if err == nil {
			_ = c.Close()
			t.Errorf("a client was made with %s", what)
		} else if !strings.HasPrefix(err.Error(), "adminclient: ") {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestCloseEndsWhatRuns(t *testing.T) {
	server := &nodes{replies: []reply{{late: time.Hour}}}
	synctest.Test(t, func(t *testing.T) {
		c := server.client(t, threeNodes)
		const calls = 5
		var running sync.WaitGroup
		for range calls {
			running.Go(func() {
				if _, err := c.PauseQueue(t.Context(), "MAIL", ""); err == nil || !strings.Contains(err.Error(), "closed") || !errors.Is(err, domain.ErrOutcomeUnknown) {
					t.Errorf("a call that runs ends with %v", err)
				}
			})
		}
		time.Sleep(time.Second)
		for range 2 {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}
		running.Wait()
		if _, err := c.Version(t.Context()); err == nil || !strings.Contains(err.Error(), "closed") {
			t.Errorf("a call afterwards ends with %v", err)
		}
		for _, err := range c.Topics(t.Context(), TopicQuery{}) {
			if err == nil || !strings.Contains(err.Error(), "closed") {
				t.Errorf("a walk afterwards ends with %v", err)
			}
		}
		synctest.Wait()
		if len(server.got) != calls {
			t.Errorf("%d requests, want %d", len(server.got), calls)
		}
	})
}

// A token that has ended is replaced, also for a call that is sent once only.
func TestTheTokenIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expired := refusal(http.StatusUnauthorized, "unauthorized")
		server := &nodes{replies: []reply{expired, {status: http.StatusAccepted, body: `{"id":"t-1"}`}}}
		var refused []string
		c, err := New(Config{HTTPBaseURL: "https://one", HTTPTransport: server, TokenSource: func(_ context.Context, token string) (string, error) {
			refused = append(refused, token)
			return "t" + string(rune('0'+len(refused))), nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		task, err := c.RunSchedule(t.Context(), "nightly")
		if err != nil || task.ID != "t-1" || len(server.got) != 2 || strings.Join(refused, ",") != ",t1" {
			t.Errorf("got %+v, %v after %d requests, and the source was told %q", task, err, len(server.got), refused)
		}
	})
}
