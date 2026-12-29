package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

func TestSettingsThatAreRefused(t *testing.T) {
	source := func(context.Context, string) (string, error) { return "t", nil }
	settings := map[string]struct {
		Settings
		want string
	}{
		"no token":                      {Settings{HTTPBaseURL: "http://a"}, "Token or TokenSource is required"},
		"a blank token":                 {Settings{HTTPBaseURL: "http://a", Token: "\n"}, "Token or TokenSource is required"},
		"two tokens":                    {Settings{HTTPBaseURL: "http://a", Token: "t", TokenSource: source}, "exclude each other"},
		"encrypted and not":             {Settings{Addr: "a:1", Token: "t", TLS: &tls.Config{}, Insecure: true}, "TLS and Insecure"},
		"TLS to an http URL":            {Settings{HTTPBaseURL: "https://a,http://b", Token: "t", TLS: &tls.Config{}}, "use https"},
		"TLS next to a transport":       {Settings{HTTPBaseURL: "https://a", Token: "t", TLS: &tls.Config{}, HTTPTransport: http.DefaultTransport}, "brings its own TLS"},
		"Insecure to an https URL":      {Settings{HTTPBaseURL: "https://a", Token: "t", Insecure: true}, "Insecure has no effect"},
		"a transport without a URL":     {Settings{Addr: "a:1", Token: "t", HTTPTransport: http.DefaultTransport}, "needs HTTPBaseURL"},
		"dial options without a stream": {Settings{HTTPBaseURL: "http://a", Token: "t", DialOptions: []grpc.DialOption{grpc.EmptyDialOption{}}}, "need Addr"},
		"not a URL":                     {Settings{HTTPBaseURL: "http://a:b:c", Token: "t"}, "is not a URL"},
		"no scheme":                     {Settings{HTTPBaseURL: "codeq.example.com", Token: "t"}, "not an http or https URL"},
		"another scheme":                {Settings{HTTPBaseURL: "grpc://codeq.example.com", Token: "t"}, "not an http or https URL"},
		"a password":                    {Settings{HTTPBaseURL: "http://me:pw-1@a", Token: "t"}, "nothing else"},
		"a query":                       {Settings{HTTPBaseURL: "http://a?x=1", Token: "t"}, "nothing else"},
		"the path of the API":           {Settings{HTTPBaseURL: "http://a/v1/codeq/", Token: "t"}, "the part before /v1/codeq"},
		"a URL for a stream":            {Settings{Addr: "a:1,http://b:1", Token: "t", DialOptions: []grpc.DialOption{grpc.EmptyDialOption{}}}, "Addr: it is host:port, and not a URL"},
		"a URL with TLS for a stream":   {Settings{Addr: "https://a:1", Token: "t"}, "Addr: it is host:port, and not a URL"},
	}
	for name, s := range settings {
		_, err := s.Remote()
		if err == nil || !strings.Contains(err.Error(), s.want) {
			t.Errorf("%s: got %v, want %q", name, err, s.want)
		}
		if err != nil && strings.Contains(err.Error(), "pw-1") {
			t.Errorf("%s: %v has the password", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: %q is more than one error", name, err)
		}
	}
}

func TestAnUnencryptedConnectionIsNamed(t *testing.T) {
	creds := []grpc.DialOption{grpc.EmptyDialOption{}}
	settings := map[string]struct {
		Settings
		warns []string
	}{
		"a stream":                       {Settings{Addr: "a:1,b:1"}, []string{"a:1", "b:1"}},
		"a URL":                          {Settings{HTTPBaseURL: "http://a, https://b"}, []string{"http://a"}},
		"on purpose":                     {Settings{Addr: "a:1", HTTPBaseURL: "http://a", Insecure: true}, nil},
		"with TLS":                       {Settings{Addr: "a:1", HTTPBaseURL: "https://a", TLS: &tls.Config{}}, nil},
		"with options of a caller":       {Settings{Addr: "a:1", DialOptions: creds}, nil},
		"with an https URL":              {Settings{HTTPBaseURL: "https://a"}, nil},
		"only the stream is in the open": {Settings{Addr: "a:1", HTTPBaseURL: "https://a"}, []string{"a:1"}},
	}
	for name, s := range settings {
		var log bytes.Buffer
		s.Token, s.Logger = "t", slog.New(slog.NewTextHandler(&log, nil))
		r, err := s.Remote()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		r.Close()
		if got := strings.Count(log.String(), "is not encrypted"); got != len(s.warns) {
			t.Errorf("%s: %d warnings, want %d:\n%s", name, got, len(s.warns), log.String())
		}
		for _, node := range s.warns {
			if !strings.Contains(log.String(), node) {
				t.Errorf("%s: no warning names %s:\n%s", name, node, log.String())
			}
		}
	}
}

func TestTheRemoteOfACompleteConfiguration(t *testing.T) {
	r, err := Settings{Addr: "a:1,b:1,c:1", HTTPBaseURL: "https://a/codeq/, https://b", Token: "t"}.Remote()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Streams.Len() != 3 || len(r.Dial) == 0 || r.URLs.Len() != 2 || r.Logger == nil {
		t.Errorf("got %+v", r)
	}
	for range r.URLs.Len() {
		if u := r.URLs.Current(); u != "https://a/codeq" && u != "https://b" {
			t.Errorf("the base URL %q", u)
		}
		r.URLs.Leave(r.URLs.Current())
	}
}

func TestTLSReachesTheTransport(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	trusts := srv.Client().Transport.(*http.Transport).TLSClientConfig
	for name, s := range map[string]struct {
		settings Settings
		reaches  bool
	}{
		"trusted":             {Settings{TLS: trusts}, true},
		"not trusted":         {Settings{}, false},
		"through a transport": {Settings{HTTPTransport: srv.Client().Transport}, true},
	} {
		s.settings.HTTPBaseURL, s.settings.Token = srv.URL, "t"
		r, err := s.settings.Remote()
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.HTTP(nil).Try(t.Context(), Request{Method: http.MethodGet})
		if (err == nil) != s.reaches {
			t.Errorf("%s: got %v", name, err)
		}
		if verdict, _ := Judge(err); err != nil && verdict != Unsent {
			t.Errorf("%s: the verdict on %v is %v, want Unsent", name, err, verdict)
		}
		r.Close()
	}
}

// The hosts file has the address of localhost, so a connection to it needs no DNS server.
// gRPC would ask one for the settings of the service all the same, which can take 20 seconds.
func TestNoDNSServerIsAskedForSettings(t *testing.T) {
	var asked atomic.Int32
	system := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = system })
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		asked.Add(1)
		return nil, errors.New("there is no DNS server")
	}}
	server, err := Settings{Addr: "localhost:1", Token: "a", Insecure: true, Logger: slog.New(slog.DiscardHandler)}.Remote()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(server.Streams.Current(), server.Dial...)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Connect()
	for state := conn.GetState(); state != connectivity.TransientFailure; state = conn.GetState() {
		if !conn.WaitForStateChange(t.Context(), state) {
			t.Fatal(t.Context().Err())
		}
	}
	if n := asked.Load(); n > 0 {
		t.Errorf("a DNS server was asked %d times", n)
	}
}
