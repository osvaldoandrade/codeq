package workerclient

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

func TestNewRefuses(t *testing.T) {
	own := &tls.Config{MinVersion: tls.VersionTLS12}
	plaintext := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	for what, cfg := range map[string]Config{
		"no address":                    {Token: "t"},
		"an address without a node":     {Addr: " , ", Token: "t"},
		"two addresses":                 {Addr: "codeq:9091", HTTPBaseURL: "https://codeq", Token: "t"},
		"no token":                      {Addr: "codeq:9091"},
		"an empty token":                {HTTPBaseURL: "https://codeq", Token: " \n"},
		"two tokens":                    {Addr: "codeq:9091", Token: "t", TokenSource: (&tokens{}).next},
		"TLS and plaintext":             {Addr: "codeq:9091", Token: "t", TLS: own, Insecure: true},
		"a name with a line break":      {Addr: "codeq:9091", Token: "t", WorkerID: "a\nb"},
		"a name that is not ASCII":      {Addr: "codeq:9091", Token: "t", WorkerID: "José"},
		"a name that is too long":       {HTTPBaseURL: "https://codeq", Token: "t", WorkerID: strings.Repeat("x", 256)},
		"a command that is no text":     {Addr: "codeq:9091", Token: "t", Commands: []string{"WORK", "\xff"}},
		"the path of the API in an URL": {HTTPBaseURL: "https://codeq/v1/codeq", Token: "t"},
		"an address in place of a URL":  {HTTPBaseURL: "codeq:8080", Token: "t"},
		"a URL in place of an address":  {Addr: "https://codeq:9091", Token: "t"},
		"TLS to an http URL":            {HTTPBaseURL: "http://codeq", Token: "t", TLS: own},
		"plaintext to an https URL":     {HTTPBaseURL: "https://codeq", Token: "t", Insecure: true},
		"options for no stream":         {HTTPBaseURL: "https://codeq", Token: "t", DialOptions: plaintext},
		"a transport for no URL":        {Addr: "codeq:9091", Token: "t", HTTPTransport: http.DefaultTransport},
		"two settings of TLS":           {HTTPBaseURL: "https://codeq", Token: "t", TLS: own, HTTPTransport: http.DefaultTransport},
	} {
		c, err := New(cfg)
		if err == nil {
			_ = c.Close()
			t.Errorf("a client was made with %s", what)
		} else if !strings.HasPrefix(err.Error(), "workerclient: ") {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestTheDefaults(t *testing.T) {
	for what, cfg := range map[string]Config{
		"nothing":            {},
		"numbers below zero": {Concurrency: -1, BatchSize: -8, LeaseSeconds: -60},
	} {
		cfg.Addr, cfg.Token, cfg.Insecure = "codeq:9091", "t", true
		c, err := New(cfg)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := c.cfg; got.Concurrency != 1 || got.BatchSize != 1 || got.LeaseSeconds != 0 || got.DrainTimeout != 25*time.Second {
			t.Errorf("%s: the settings are %+v", what, got)
		}
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestTheNameOfAWorker(t *testing.T) {
	name := func(id string) string {
		c, err := New(Config{Addr: "codeq:9091", Token: "t", Insecure: true, WorkerID: id})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.cfg.WorkerID
	}
	if got := name(" worker 7\n"); got != "worker 7" {
		t.Errorf("the name is %q", got)
	}
	// Two workers must not be taken for one.
	if one, other := name(""), name(" "); one == other || !domain.ValidWorkerID(one) {
		t.Errorf("two workers without a name are %q and %q", one, other)
	}
	for host, want := range map[string]string{
		"pod-1.example": "pod-1.example-", "": "", "José's Mac": "Jos-'s-Mac-", "\u202e\x00": "--", strings.Repeat("x", 300): strings.Repeat("x", 246) + "-",
	} {
		if got := newName(host); !strings.HasPrefix(got, want) || len(got) != len(want)+8 || !domain.ValidWorkerID(got) {
			t.Errorf("the name of a worker on the host %q is %q", host, got)
		}
	}
}

// Whoever has a flag for each address tells its users which one is wrong.
func TestAWrongAddress(t *testing.T) {
	expect := func(what string, err error, field, reason string) {
		t.Helper()
		var wrong *AddressError
		if !errors.As(err, &wrong) || wrong.Field != field || wrong.Reason != reason || !strings.Contains(err.Error(), field+": "+reason) {
			t.Errorf("%s: the error is %v with %+v, want %s: %s", what, err, wrong, field, reason)
		}
	}
	_, err := New(Config{Addr: "codeq:9091,http://codeq:9091", Token: "t"})
	expect("a URL", err, "Addr", "it is host:port, and not a URL")
	_, err = New(Config{HTTPBaseURL: "codeq:8080", Token: "t"})
	expect("no URL", err, "HTTPBaseURL", `it is not an http or https URL: "codeq:8080"`)

	// The first claim was answered, and then something else has taken the place of the server.
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		var reported error
		w := q.run(t, Config{}, func(ctx context.Context, task Task) Result {
			q.mu.Lock()
			q.refuse = fails("", remote.WrongURL("is that another server?"), time.Hour)
			q.mu.Unlock()
			reported = task.ReportProgress(ctx, 1)
			return Completed(nil)
		})
		after(time.Second)
		expect("a report", reported, "HTTPBaseURL", "is that another server?")
		if _, err := w.stop(); err != nil {
			t.Errorf("Run returned %v", err)
		}
		expect("the end of the task", w.onlyEnd(t), "HTTPBaseURL", "is that another server?")
	})
}
