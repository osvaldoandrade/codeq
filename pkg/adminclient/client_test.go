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
	for what, tc := range map[string]struct {
		cfg    Config
		reason string // of an AddressError
	}{
		"no address":                   {Config{Token: "t"}, noAddress},
		"addresses without a node":     {Config{HTTPBaseURL: " , ", Token: "t"}, noAddress},
		"no token":                     {Config{HTTPBaseURL: "https://codeq"}, ""},
		"an empty token":               {Config{HTTPBaseURL: "https://codeq", Token: " \n"}, ""},
		"two tokens":                   {Config{HTTPBaseURL: "https://codeq", Token: "t", TokenSource: source}, ""},
		"an address in place of a URL": {Config{HTTPBaseURL: "codeq:8080", Token: "t"}, `it is not an http or https URL: "codeq:8080"`},
		"the path of the API":          {Config{HTTPBaseURL: "https://codeq/v1/codeq", Token: "t"}, `it is the part before /v1/codeq, which the client adds itself: "https://codeq/v1/codeq"`},
		"TLS to an http URL":           {Config{HTTPBaseURL: "http://codeq", Token: "t", TLS: own}, ""},
		"plaintext to an https URL":    {Config{HTTPBaseURL: "https://codeq", Token: "t", Insecure: true}, ""},
		"two settings of TLS":          {Config{HTTPBaseURL: "https://codeq", Token: "t", TLS: own, HTTPTransport: http.DefaultTransport}, ""},
	} {
		c, err := New(tc.cfg)
		if err == nil {
			_ = c.Close()
			t.Errorf("a client was made with %s", what)
			continue
		}
		if !strings.HasPrefix(err.Error(), "adminclient: ") || reasonOf(err) != tc.reason || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("%s: %v, and the address is wrong because %q", what, err, reasonOf(err))
		}
	}
	// What else is wrong is said too.
	if _, err := New(Config{HTTPBaseURL: "codeq:8080"}); reasonOf(err) == "" || !strings.Contains(err.Error(), "Token or TokenSource is required") {
		t.Errorf("neither an address nor a token: %v", err)
	}
}

// reasonOf returns the reason of an AddressError, and nothing for another error.
func reasonOf(err error) string {
	var wrong *AddressError
	if !errors.As(err, &wrong) {
		return ""
	}
	return wrong.Reason
}

// Whoever has a flag for the address tells its users that the flag is wrong.
func TestTheAddressOfSomethingElse(t *testing.T) {
	for what, tc := range map[string]struct {
		status int
		reason string
	}{
		"another server": {http.StatusNotFound, "http://one answered Not Found without an error of codeQ; is that another server?"},
		"a redirect":     {http.StatusMovedPermanently, `http://one answered Moved Permanently without an error of codeQ; the client does not follow the redirect to ""`},
		"a failure":      {http.StatusBadGateway, ""},
		"no token":       {http.StatusUnauthorized, ""},
	} {
		synctest.Test(t, func(t *testing.T) {
			c := (&nodes{replies: []reply{{status: tc.status, body: "<html>"}}}).client(t, oneNode)
			_, err := c.GetTopic(t.Context(), "orders")
			if err == nil || reasonOf(err) != tc.reason || tc.reason != "" && err.Error() != "adminclient: HTTPBaseURL: "+tc.reason {
				t.Errorf("%s: %v, and the address is wrong because %q", what, err, reasonOf(err))
			}
		})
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
