package producerclient

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
)

func TestNewRefuses(t *testing.T) {
	own := &tls.Config{MinVersion: tls.VersionTLS12}
	plaintext := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	source := func(context.Context, string) (string, error) { return "t", nil }
	for what, cfg := range map[string]Config{
		"no address":                    {Token: "t"},
		"addresses without a node":      {Addr: " , ", HTTPBaseURL: ",", Token: "t"},
		"no token":                      {Addr: "codeq:9092"},
		"an empty token":                {HTTPBaseURL: "https://codeq", Token: " \n"},
		"two tokens":                    {Addr: "codeq:9092", Token: "t", TokenSource: source},
		"TLS and plaintext":             {Addr: "codeq:9092", Token: "t", TLS: own, Insecure: true},
		"the path of the API in an URL": {HTTPBaseURL: "https://codeq/v1/codeq", Token: "t"},
		"an address in place of a URL":  {Addr: "codeq:9092", HTTPBaseURL: "codeq:8080", Token: "t"},
		"a URL in place of an address":  {Addr: "https://codeq:9092", Token: "t"},
		"TLS to an http URL":            {Addr: "codeq:9092", HTTPBaseURL: "http://codeq", Token: "t", TLS: own},
		"plaintext to an https URL":     {HTTPBaseURL: "https://codeq", Token: "t", Insecure: true},
		"options for no stream":         {HTTPBaseURL: "https://codeq", Token: "t", DialOptions: plaintext},
		"a transport for no URL":        {Addr: "codeq:9092", Token: "t", HTTPTransport: http.DefaultTransport},
		"two settings of TLS":           {HTTPBaseURL: "https://codeq", Token: "t", TLS: own, HTTPTransport: http.DefaultTransport},
	} {
		c, err := New(cfg)
		if err == nil {
			_ = c.Close()
			t.Errorf("a client was made with %s", what)
		} else if !strings.HasPrefix(err.Error(), "producerclient: ") {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// expectWrong fails the test unless err is an AddressError with this field and this reason.
func expectWrong(t *testing.T, err error, field, reason string) {
	t.Helper()
	var wrong *AddressError
	if !errors.As(err, &wrong) || wrong.Field != field || wrong.Reason != reason || !strings.Contains(err.Error(), "producerclient: "+field+": "+reason) {
		t.Errorf("the error is %v with %+v, want %s: %s", err, wrong, field, reason)
	}
}

// Whoever has a flag for each address tells its users which one is wrong.
func TestAWrongAddress(t *testing.T) {
	_, err := New(Config{Addr: "codeq:9092,http://codeq:9092", HTTPBaseURL: "https://codeq", Token: "t"})
	expectWrong(t, err, "Addr", "it is host:port, and not a URL")
	_, err = New(Config{Addr: "codeq:9092", HTTPBaseURL: "codeq:8080"})
	expectWrong(t, err, "HTTPBaseURL", `it is not an http or https URL: "codeq:8080"`)
	if !strings.Contains(err.Error(), "Token or TokenSource is required") {
		t.Errorf("%v does not say what else is wrong", err)
	}

	onAPI(t, func(r *http.Request, _ string) (int, string) { return http.StatusNotFound, r.URL.Host }, func(t *testing.T, c *Client) {
		t.Helper()
		_, err := c.Get(t.Context(), "a")
		expectWrong(t, err, "HTTPBaseURL", c.api.Nodes().Current()+" answered Not Found without an error of codeQ; is that another server?")
	})
	onStage(t, 1, 1, func(st *stage) {
		go func() { st.Next().End(codes.Unimplemented) }()
		_, err := st.Produce(st.t.Context(), CreateRequest{Command: "WORK"})
		expectWrong(st.t, err, "Addr", "10.0.0.1:9091 is not the producer stream of a codeQ server of v0.9.0 or later: ended by the test")
	})
}
