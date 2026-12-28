package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// serve starts a server and returns its base URL.
func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// breaks answers a request by closing its connection.
func breaks(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	panic(http.ErrAbortHandler)
}

// nobody returns the base URL of a node that is gone.
func nobody(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return "http://" + l.Addr().String()
}

// client returns an HTTP that begins with the first node.
func client(t *testing.T, tokens *Tokens, nodes ...string) *HTTP {
	t.Helper()
	transport := NewTransport()
	t.Cleanup(transport.CloseIdleConnections)
	addresses := NewAddresses(nodes)
	addresses.at = 0
	return NewHTTP(transport, addresses, tokens, http.Header{"X-Worker-Id": {"w-1"}})
}

func static() *Tokens { return NewTokens("secret", nil) }

func TestTrySendsTheRequest(t *testing.T) {
	var got http.Request
	var body []byte
	h := client(t, static(), serve(t, func(w http.ResponseWriter, r *http.Request) {
		got, body = *r, make([]byte, r.ContentLength)
		_, _ = io.ReadFull(r.Body, body)
		w.Header().Set("X-Request-Id", "req-1")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"t-1"}`))
	}))
	answer, err := h.Try(t.Context(), Request{
		Method: http.MethodPost, Path: "/v1/codeq/tasks/a%2Fb", Query: url.Values{"limit": {"5"}}, Body: []byte(`{"command":"x"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var task struct{ ID string }
	if err := answer.Decode(&task); err != nil || task.ID != "t-1" || answer.Status != http.StatusAccepted || answer.Header.Get("X-Request-Id") != "req-1" {
		t.Errorf("got %+v, %v from %d", task, err, answer.Status)
	}
	if got.Method != http.MethodPost || got.URL.RequestURI() != "/v1/codeq/tasks/a%2Fb?limit=5" || string(body) != `{"command":"x"}` {
		t.Errorf("sent %s %s %s", got.Method, got.URL.RequestURI(), body)
	}
	want := http.Header{"Authorization": {"Bearer secret"}, "X-Worker-Id": {"w-1"}, "Content-Type": {"application/json"}}
	for name, values := range want {
		if !slices.Equal(got.Header[name], values) {
			t.Errorf("sent %s: %q, want %q", name, got.Header[name], values)
		}
	}
}

func TestDecodeSaysWhatIsWrong(t *testing.T) {
	var v struct{}
	for _, body := range []string{"", "<html>", "{} {}", `{"a":`} {
		if err := (&Answer{Body: []byte(body)}).Decode(&v); err == nil || !strings.Contains(err.Error(), "JSON") {
			t.Errorf("%q is read with %v", body, err)
		}
	}
}

// Many IDs are whole numbers above 2^53, which a float64 does not hold.
func TestDecodeKeepsNumbers(t *testing.T) {
	var v map[string]any
	if err := (&Answer{Body: []byte(`{"id":9007199254740993}` + "\n")}).Decode(&v); err != nil || v["id"] != json.Number("9007199254740993") {
		t.Errorf("read %v, %v", v, err)
	}
}

// A request that only reads leaves no doubt behind, however it fails.
func TestARequestThatOnlyReads(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"it breaks off": breaks,
		"the server fails": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		},
		"a proxy gives up":  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGatewayTimeout) },
		"it takes too long": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			node := serve(t, handler)
			for method, unclear := range map[string]bool{http.MethodGet: false, http.MethodDelete: true} {
				h := client(t, static(), node)
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				if _, err := h.Do(ctx, Request{Method: method}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrOutcomeUnknown) != unclear {
					t.Errorf("a %s fails with %v, and nobody knows whether it was applied: %v", method, err, errors.Is(err, domain.ErrOutcomeUnknown))
				}
			}
		})
	}
}

func TestAnErrorAnswerIsTheErrorOfTheServer(t *testing.T) {
	answers := map[string]struct {
		status  int
		header  map[string]string
		body    string
		is      error
		verdict Verdict
		wait    time.Duration
		text    string
	}{
		"a refusal": {
			status: 404, header: map[string]string{"X-Request-Id": "req-8"}, body: `{"error":"task_not_found","message":"no such task"}`,
			is: domain.ErrTaskNotFound, verdict: Refused, text: "task_not_found: no such task",
		},
		"with a wait": {
			status: 429, header: map[string]string{"Retry-After": "7"}, body: `{"error":"rate_limited","message":"slow"}`,
			is: domain.ErrRateLimited, verdict: Later, wait: 7 * time.Second,
		},
		"the server failed": {
			status: 500, header: map[string]string{"X-Request-Id": "req-9"}, body: `{"error":"internal","message":"oops"}`,
			is: domain.ErrInternal, verdict: Unclear, text: "internal: oops (request req-9)",
		},
		"a refusal of a later release": {
			status: 409, body: `{"error":"frozen","message":"the queue is frozen"}`,
			is: nil, verdict: Refused, text: "frozen: the queue is frozen",
		},
		"a failure of a later release": {
			status: 503, body: `{"error":"moving","message":"the shard moves"}`,
			is: domain.ErrOutcomeUnknown, verdict: Unclear, text: "moving",
		},
		"one that names a wait": {
			status: 503, header: map[string]string{"Retry-After": "2"}, body: `{"error":"moving","message":"the shard moves"}`,
			verdict: Later, wait: 2 * time.Second, text: "moving",
		},
		"a proxy without a server": {status: 502, body: "<html>", is: domain.ErrOutcomeUnknown, verdict: Unclear, text: "502 Bad Gateway"},
		"a proxy that waited":      {status: 408, is: domain.ErrOutcomeUnknown, verdict: Unclear, text: "408"},
		"a proxy with a limit":     {status: 413, is: domain.ErrPayloadTooLarge, verdict: Refused},
		"a proxy with a login":     {status: 401, header: map[string]string{"X-Request-Id": "req-7"}, is: domain.ErrUnauthorized, verdict: Refused},
		"a proxy with a rate": {
			status: 429, header: map[string]string{"Retry-After": "3"}, body: `{"detail":"slow"}`,
			is: domain.ErrRateLimited, verdict: Later, wait: 3 * time.Second,
		},
		"another server": {status: 404, body: "404 page not found", verdict: Refused, text: "without an error of codeQ; is that another server?"},
		"a redirect": {
			status: 307, header: map[string]string{"Location": "https://other.example.com"},
			verdict: Refused, text: `does not follow the redirect to "https://other.example.com"`,
		},
	}
	for name, a := range answers {
		t.Run(name, func(t *testing.T) {
			h := client(t, static(), serve(t, func(w http.ResponseWriter, _ *http.Request) {
				for key, value := range a.header {
					w.Header().Set(key, value)
				}
				w.WriteHeader(a.status)
				_, _ = w.Write([]byte(a.body))
			}))
			_, err := h.Try(t.Context(), Request{Method: http.MethodPost, Path: "/x"})
			if err == nil || a.is != nil && !errors.Is(err, a.is) || !strings.Contains(err.Error(), a.text) {
				t.Errorf("got %v, want %v and %q", err, a.is, a.text)
			}
			var refused *domain.Error
			if errors.As(err, &refused); refused != nil && refused != domain.ErrOutcomeUnknown && refused.RequestID != a.header["X-Request-Id"] {
				t.Errorf("%v has the request %q, want %q", err, refused.RequestID, a.header["X-Request-Id"])
			}
			if verdict, wait := Judge(err); verdict != a.verdict || wait != a.wait {
				t.Errorf("the verdict on %v is %v after %v, want %v after %v", err, verdict, wait, a.verdict, a.wait)
			}
		})
	}
}

// A good answer can refuse a part of the request.
func TestARefusalInAGoodAnswer(t *testing.T) {
	answer := &Answer{Header: http.Header{"X-Request-Id": {"req-9"}}}
	for code, want := range map[string]domain.Error{
		"queue_full": {Code: "queue_full", Message: "because", RequestID: "req-9"},
		"internal":   {Code: "internal", Message: "because (request req-9)", RequestID: "req-9"},
	} {
		var refused *domain.Error
		if err := answer.Refusal(code, "because"); !errors.As(err, &refused) || *refused != want {
			t.Errorf("%s is %+v, want %+v", code, refused, want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	soon := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	for value, between := range map[string][2]time.Duration{
		"":                              {0, 0},
		"later":                         {0, 0},
		"-5":                            {0, 0},
		"12":                            {12 * time.Second, 12 * time.Second},
		soon:                            {80 * time.Second, 90 * time.Second},
		"Mon, 02 Jan 2006 15:04:05 GMT": {0, 0},
	} {
		if got := retryAfter(http.Header{"Retry-After": {value}}); got < between[0] || got > between[1] {
			t.Errorf("%q is %v, want %v", value, got, between)
		}
	}
}

func TestARefusedTokenIsReplacedOnce(t *testing.T) {
	var source numbered
	var seen []string
	accepts := "t2"
	h := client(t, NewTokens("", source.token), serve(t, func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if seen = append(seen, token); token != accepts {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized","message":"expired"}`))
		}
	}))
	if _, err := h.Do(t.Context(), Request{Method: http.MethodGet}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"t1", "t2"}; !slices.Equal(seen, want) {
		t.Fatalf("the server has seen %q, want %q", seen, want)
	}

	// Now no token is good. Two of them are enough to know.
	seen, accepts = nil, "none"
	if _, err := h.Do(t.Context(), Request{Method: http.MethodGet}); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("got %v, want unauthorized", err)
	}
	if want := []string{"t2", "t3"}; !slices.Equal(seen, want) {
		t.Errorf("the server has seen %q, want %q", seen, want)
	}
	if want := []string{"", "t1", "t2"}; !slices.Equal(source.refused, want) {
		t.Errorf("the source was told %q, want %q", source.refused, want)
	}
}

func TestAStaticTokenIsRefusedAtOnce(t *testing.T) {
	var asked atomic.Int32
	h := client(t, static(), serve(t, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	if _, err := h.Do(t.Context(), Request{Method: http.MethodGet}); !errors.Is(err, domain.ErrUnauthorized) || asked.Load() != 1 {
		t.Errorf("got %v after %d requests", err, asked.Load())
	}
}

func TestANodeThatCannotDoItIsLeft(t *testing.T) {
	good := serve(t, func(http.ResponseWriter, *http.Request) {})
	answers := func(status int, code string) string {
		return serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":%q,"message":"because"}`, code)
		})
	}
	nodes := map[string]struct {
		url     string
		verdict Verdict
	}{
		"gone":                        {url: nobody(t), verdict: Unsent},
		"broken":                      {url: serve(t, breaks), verdict: Unclear},
		"without a proxy":             {url: serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }), verdict: Unclear},
		"without a leader":            {url: answers(http.StatusServiceUnavailable, "leader_unavailable"), verdict: Later},
		"without a way to the leader": {url: answers(http.StatusGatewayTimeout, "leader_forward_timeout"), verdict: Unclear},
		"with a broken disk":          {url: answers(http.StatusInternalServerError, "internal"), verdict: Unclear},
	}
	for name, node := range nodes {
		t.Run(name, func(t *testing.T) {
			h := client(t, static(), node.url, good)
			r := Request{Method: http.MethodPost, Path: "/x", Body: []byte(`{}`)}
			_, err := h.Try(t.Context(), r)
			if verdict, _ := Judge(err); verdict != node.verdict {
				t.Fatalf("the verdict on %v is %v, want %v", err, verdict, node.verdict)
			}
			if got := h.Nodes().Current(); got != good {
				t.Fatalf("the client stays at %s", got)
			}
			h = client(t, static(), node.url, good)
			if _, err := h.Do(t.Context(), r); err != nil {
				t.Errorf("the other node was not asked: %v", err)
			}
		})
	}
}

// A refusal, and a caller who does not wait any longer, say nothing about the node.
func TestANodeThatAnswersIsKept(t *testing.T) {
	refuses := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"task_not_found"}`))
	})
	h := client(t, static(), refuses, "http://other")
	if _, err := h.Try(t.Context(), Request{Method: http.MethodGet}); !errors.Is(err, domain.ErrTaskNotFound) || h.Nodes().Current() != refuses {
		t.Errorf("after %v the client is at %s", err, h.Nodes().Current())
	}

	arrived := make(chan struct{})
	holds := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		<-r.Context().Done()
	})
	h = client(t, static(), holds, "http://other")
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-arrived
		cancel()
	}()
	_, err := h.Try(ctx, Request{Method: http.MethodPost, Body: []byte(`{}`)})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, domain.ErrOutcomeUnknown) || h.Nodes().Current() != holds {
		t.Errorf("after %v the client is at %s", err, h.Nodes().Current())
	}
}

func TestSilenceEndsARequest(t *testing.T) {
	silent := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	h := client(t, static(), silent, "http://other")
	h.silence = 50 * time.Millisecond
	_, err := h.Try(t.Context(), Request{Method: http.MethodPost, Body: []byte(`{}`)})
	if !errors.Is(err, errSilent) || !errors.Is(err, domain.ErrOutcomeUnknown) || h.Nodes().Current() != "http://other" {
		t.Errorf("after %v the client is at %s", err, h.Nodes().Current())
	}
}

// A long poll may take its time, and so may an answer or a body that is long, as long
// as something of it moves.
func TestWhatMovesIsNotSilent(t *testing.T) {
	const pieces, every = 8, 40 * time.Millisecond
	slow := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/wait" {
			time.Sleep(pieces * every)
			return
		}
		for range pieces {
			_, _ = w.Write([]byte("piece "))
			w.(http.Flusher).Flush()
			time.Sleep(every)
		}
	})
	h := client(t, static(), slow)
	h.silence = 3 * every
	answer, err := h.Try(t.Context(), Request{Method: http.MethodGet, Path: "/pieces"})
	if err != nil || strings.Count(string(answer.Body), "piece") != pieces {
		t.Errorf("a long answer: %v", err)
	}
	if _, err := h.Try(t.Context(), Request{Method: http.MethodGet, Path: "/wait", Wait: pieces * every}); err != nil {
		t.Errorf("a long poll: %v", err)
	}
}

func TestAnAnswerThatBreaksOff(t *testing.T) {
	half := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"id":`))
	})
	h := client(t, static(), half)
	_, err := h.Try(t.Context(), Request{Method: http.MethodPost})
	if verdict, _ := Judge(err); verdict != Unclear {
		t.Errorf("the verdict on %v is %v, want Unclear", err, verdict)
	}
}

// into returns a Download that copies the body to a writer.
func into(w io.Writer) func(io.Reader) error {
	return func(body io.Reader) error {
		_, err := io.Copy(w, body)
		return err
	}
}

type fullDisk struct{}

var errFull = errors.New("no space left")

func (fullDisk) Write([]byte) (int, error) { return 0, errFull }

func TestDownload(t *testing.T) {
	h := client(t, static(), serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("a backup")) }))
	var file bytes.Buffer
	if answer, err := h.Try(t.Context(), Request{Method: http.MethodPost, Download: into(&file)}); err != nil || file.String() != "a backup" || answer.Body != nil {
		t.Errorf("got %q, %v", file.String(), err)
	}
	if _, err := h.Try(t.Context(), Request{Method: http.MethodPost, Download: into(fullDisk{})}); !errors.Is(err, errFull) || errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Errorf("got %v, want the error of the writer", err)
	}
}

// The writer has the first half then. A second try would write the whole behind it.
func TestADownloadThatBreaksOffIsNotRepeated(t *testing.T) {
	var asked atomic.Int32
	h := client(t, static(), serve(t, func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("half"))
	}))
	var file bytes.Buffer
	_, err := h.Do(t.Context(), Request{Method: http.MethodPost, Download: into(&file)})
	if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, domain.ErrOutcomeUnknown) || !strings.Contains(err.Error(), h.Nodes().Current()) {
		t.Errorf("got %v, want the node and the early end of the answer", err)
	}
	if file.String() != "half" || asked.Load() != 1 {
		t.Errorf("the file has %q after %d requests", file.String(), asked.Load())
	}
}

// slowDisk takes its time for each piece.
type slowDisk time.Duration

func (d slowDisk) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(d))
	return len(p), nil
}

// Only the server can be silent, not the one who reads.
func TestADownloadMayBeSlow(t *testing.T) {
	const silence = 100 * time.Millisecond
	h := client(t, static(), serve(t, func(w http.ResponseWriter, r *http.Request) {
		for range 3 {
			_, _ = w.Write([]byte("piece "))
			w.(http.Flusher).Flush()
		}
		if r.URL.Path == "/stops" {
			<-r.Context().Done()
		}
	}))
	h.silence = silence
	if _, err := h.Try(t.Context(), Request{Method: http.MethodPost, Download: into(slowDisk(3 * silence))}); err != nil {
		t.Errorf("a slow writer: %v", err)
	}
	began := time.Now()
	if _, err := h.Try(t.Context(), Request{Method: http.MethodPost, Path: "/stops", Download: into(io.Discard), Wait: silence}); !errors.Is(err, errSilent) {
		t.Errorf("a server that says nothing more: %v", err)
	}
	if took := time.Since(began); took < 2*silence {
		t.Errorf("the client gave up after %v, and the server may take %v", took, 2*silence)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A transport of the caller may say nothing about what it does. Then the request may
// have been sent.
func TestATransportThatReportsNothing(t *testing.T) {
	h := NewHTTP(roundTrip(func(*http.Request) (*http.Response, error) { return nil, errRefusedConnection }),
		NewAddresses([]string{"http://node"}), static(), nil)
	_, err := h.Try(t.Context(), Request{Method: http.MethodPost})
	if verdict, _ := Judge(err); verdict != Unclear || !errors.Is(err, errRefusedConnection) {
		t.Errorf("the verdict on %v is %v, want Unclear", err, verdict)
	}
}

// Nor does anybody know then when the server begins to wait, so a long poll has its
// whole time.
func TestALongPollOverSuchATransport(t *testing.T) {
	const wait = 30 * time.Second
	for name, c := range map[string]struct {
		answers time.Duration // when the server answers
		returns time.Duration
		err     error
	}{
		"the server answers after its wait": {wait, wait, nil},
		"the server does not answer":        {time.Hour, wait + maxSilence, errSilent},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := NewHTTP(roundTrip(func(r *http.Request) (*http.Response, error) {
					_, _ = io.Copy(io.Discard, r.Body)
					select {
					case <-time.After(c.answers):
						return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}), NewAddresses([]string{"http://node"}), static(), nil)
				began := time.Now()
				_, err := h.Try(t.Context(), Request{Method: http.MethodPost, Body: []byte(`{}`), Wait: wait})
				if took := time.Since(began); took != c.returns || !errors.Is(err, c.err) {
					t.Errorf("the request returned %v after %v, want %v after %v", err, took, c.err, c.returns)
				}
			})
		})
	}
}

func TestARequestThatCannotBeMade(t *testing.T) {
	h := client(t, static(), "http://node")
	if _, err := h.Do(t.Context(), Request{Method: "no method"}); err == nil {
		t.Error("a method with a space was sent")
	}
	none := client(t, NewTokens("", func(context.Context, string) (string, error) { return "", errRefusedConnection }), "http://node")
	if _, err := none.Do(t.Context(), Request{Method: http.MethodGet}); !errors.Is(err, errRefusedConnection) {
		t.Errorf("got %v, want the error of the token source", err)
	}
}
