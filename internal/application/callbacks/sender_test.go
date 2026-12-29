package callbacks

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/testutil/spans"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
)

const eventBody = `{"id":"evt-1","result":{"html":"<b>&</b>"}}`

// receiver is a server that keeps the requests it gets.
type receiver struct {
	*httptest.Server
	mu   sync.Mutex
	got  []*http.Request
	body []string
}

func newReceiver(t *testing.T, answer http.HandlerFunc) *receiver {
	t.Helper()
	r := &receiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got, r.body = append(r.got, req), append(r.body, string(body))
		r.mu.Unlock()
		if answer != nil {
			answer(w, req)
		}
	}))
	t.Cleanup(r.Close)
	return r
}

// requests returns what the receiver got: "METHOD path body".
func (r *receiver) requests() (all []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, req := range r.got {
		all = append(all, req.Method+" "+req.URL.Path+" "+r.body[i])
	}
	return all
}

// webhook is the URL of a receiver with secrets in every part that can hold one.
func (r *receiver) webhook() string {
	return strings.Replace(r.URL, "http://", "http://user:s3cret@", 1) + "/s3cret?token=s3cret"
}

// senderFor returns a sender that keeps to a policy, and closes its connections at
// the end of the test.
func senderFor(t *testing.T, cfg webhookpolicy.Config, secret string) *HTTPSender {
	t.Helper()
	policy, err := webhookpolicy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	client := policy.HTTPClient(5 * time.Second)
	t.Cleanup(client.CloseIdleConnections)
	return NewHTTPSender(client, secret)
}

func owedTo(webhook string) callback.Owed {
	return callback.Owed{Body: []byte(eventBody), Delivery: callback.Delivery{
		ID: "evt-1", Type: callback.TaskCompleted, TenantID: "acme", TaskID: "t-1", Command: "send", Webhook: webhook, Attempts: 2,
		TraceParent: spans.TraceParent, TraceState: spans.TraceState,
	}}
}

// TestACallbackAsItsReceiverSeesIt: the event, byte for byte, with its ID, the
// number of the attempt and a signature that the receiver can check.
func TestACallbackAsItsReceiverSeesIt(t *testing.T) {
	recorded := spans.Record(t)
	hook := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if failure := senderFor(t, webhookpolicy.Config{}, " key ").Send(context.Background(), owedTo(hook.webhook())); failure != nil {
		t.Fatal(failure)
	}
	if got := hook.requests(); !slices.Equal(got, []string{"POST /s3cret " + eventBody}) {
		t.Fatalf("the receiver got %q", got)
	}
	header := hook.got[0].Header
	sent, err := strconv.ParseInt(header.Get("X-CodeQ-Timestamp"), 10, 64)
	if err != nil || time.Since(time.Unix(sent, 0)).Abs() > time.Minute {
		t.Errorf("sent at %q", header.Get("X-CodeQ-Timestamp"))
	}
	if _, signature := callback.Sign(" key ", time.Unix(sent, 0), []byte(eventBody)); header.Get("X-CodeQ-Signature") != signature {
		t.Errorf("the signature is %q, want %q", header.Get("X-CodeQ-Signature"), signature)
	}
	for name, want := range map[string]string{"Content-Type": "application/json", "X-CodeQ-Event-Id": "evt-1", "X-CodeQ-Delivery-Attempt": "3", "Tracestate": spans.TraceState} {
		if got := header.Get(name); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	if user, password, _ := hook.got[0].BasicAuth(); user != "user" || password != "s3cret" {
		t.Error("the receiver does not get the credentials in its URL")
	}
	span := recorded.GetSpans()
	if len(span) != 1 || span[0].Name != "codeq.webhook.task_result" || span[0].Parent.SpanID().String() != spans.SpanID || span[0].Status.Code != codes.Unset {
		t.Fatalf("spans: %+v", span)
	}
	if want := "00-" + spans.TraceID + "-" + span[0].SpanContext.SpanID().String() + "-01"; header.Get("Traceparent") != want {
		t.Errorf("the receiver continues %q, want %q", header.Get("Traceparent"), want)
	}
	for _, attribute := range span[0].Attributes {
		if strings.Contains(attribute.Value.String(), "s3cret") {
			t.Errorf("the span shows the webhook: %v", attribute)
		}
	}

	unsigned := newReceiver(t, nil)
	if failure := senderFor(t, webhookpolicy.Config{}, "  ").Send(context.Background(), owedTo(unsigned.URL)); failure != nil {
		t.Fatal(failure)
	}
	if header := unsigned.got[0].Header; header.Get("X-CodeQ-Signature") != "" || header.Get("X-CodeQ-Timestamp") != "" {
		t.Error("a callback is signed without a secret")
	}
}

// TestOnlySuccessDelivers: whatever else the receiver answers, it does not have the
// callback, and its answer shows that it is there.
func TestOnlySuccessDelivers(t *testing.T) {
	t.Parallel()
	status := make(chan int, 1)
	hook := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(<-status)
		_, _ = io.WriteString(w, strings.Repeat("x", 100))
	})
	sender := senderFor(t, webhookpolicy.Config{}, "")
	for code, want := range map[int]string{
		200: "", 201: "", 202: "", 299: "",
		300: "answered 300, a redirect that is not followed", 304: "answered 304, a redirect that is not followed",
		400: "answered 400", 404: "answered 404", 410: "answered 410", 429: "answered 429", 500: "answered 500", 503: "answered 503",
	} {
		status <- code
		failure := sender.Send(context.Background(), owedTo(hook.webhook()))
		if want == "" {
			if failure != nil {
				t.Errorf("%d: %+v", code, failure)
			}
			continue
		}
		if failure == nil || *failure != (callback.Failure{Reason: want, Answered: true}) {
			t.Errorf("%d: %+v, want %q", code, failure, want)
		}
	}
}

// TestRedirects: a receiver can send the callback on, if it arrives there as it
// is. The URL it came from stays with the first receiver.
func TestRedirects(t *testing.T) {
	t.Parallel()
	for code, follows := range map[int]bool{301: false, 302: false, 303: false, 307: true, 308: true} {
		target := newReceiver(t, nil)
		hop := newReceiver(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL+"/moved", code) })
		failure := senderFor(t, webhookpolicy.Config{}, "key").Send(context.Background(), owedTo(hop.webhook()))
		if !follows {
			if failure == nil || failure.Reason != "answered "+strconv.Itoa(code)+", a redirect that is not followed" || !failure.Answered || len(target.requests()) != 0 {
				t.Errorf("%d: %+v, and the next server got %q", code, failure, target.requests())
			}
			continue
		}
		if got := target.requests(); failure != nil || !slices.Equal(got, []string{"POST /moved " + eventBody}) {
			t.Errorf("%d: %+v, and the next server got %q", code, failure, got)
			continue
		}
		header := target.got[0].Header
		if header.Get("X-CodeQ-Event-Id") != "evt-1" || header.Get("X-CodeQ-Signature") == "" {
			t.Errorf("%d: the event arrives without its headers: %v", code, header)
		}
		for name, values := range header {
			if strings.Contains(strings.Join(values, " "), "s3cret") {
				t.Errorf("%d: the next server learns the webhook from %s", code, name)
			}
		}
	}
}

func TestARedirectThatNeverEnds(t *testing.T) {
	t.Parallel()
	loop := newReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/again", http.StatusTemporaryRedirect)
	})
	failure := senderFor(t, webhookpolicy.Config{}, "").Send(context.Background(), owedTo(loop.webhook()))
	if failure == nil || !failure.Answered || failure.Final || len(loop.requests()) != 1+maxRedirects {
		t.Fatalf("%+v after %d requests", failure, len(loop.requests()))
	}
}

// TestTheOutboundPolicyHoldsEveryStep: the webhook itself, the address behind its
// name and every redirect. Another attempt would end the same way.
func TestTheOutboundPolicyHoldsEveryStep(t *testing.T) {
	t.Parallel()
	inside := newReceiver(t, nil)
	byName := strings.Replace(inside.webhook(), "127.0.0.1", "localhost", 1)
	outside := newReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inside.URL, http.StatusTemporaryRedirect)
	})
	for name, tc := range map[string]struct {
		cfg     webhookpolicy.Config
		webhook string
		reason  string
	}{
		"an address": {webhookpolicy.Config{DenyPrivateNetworks: true}, inside.webhook(), `127.0.0.1`},
		"a name":     {webhookpolicy.Config{DenyPrivateNetworks: true}, byName, ``},
		"a scheme":   {webhookpolicy.Config{AllowedSchemes: []string{"https"}}, inside.webhook(), `scheme "http"`},
		"a redirect": {webhookpolicy.Config{AllowedHosts: []string{"localhost"}}, strings.Replace(outside.webhook(), "127.0.0.1", "localhost", 1), `host "127.0.0.1"`},
	} {
		failure := senderFor(t, tc.cfg, "").Send(context.Background(), owedTo(tc.webhook))
		if failure == nil || !failure.Final || failure.Answered || !strings.HasPrefix(failure.Reason, "destination not allowed: ") || !strings.Contains(failure.Reason, tc.reason) {
			t.Errorf("%s: %+v", name, failure)
		} else if strings.Contains(failure.Reason, "s3cret") {
			t.Errorf("%s: the reason shows the webhook: %s", name, failure.Reason)
		}
	}
	if got := inside.requests(); len(got) != 0 {
		t.Fatalf("the server that nobody may call got %q", got)
	}
}

// TestWhyACallbackDidNotArrive: the words say what is wrong with the receiver, and
// never its URL. All of them allow another attempt but the last.
func TestWhyACallbackDidNotArrive(t *testing.T) {
	recorded := spans.Record(t)
	leave := make(chan struct{})
	silent := newReceiver(t, func(http.ResponseWriter, *http.Request) { <-leave })
	t.Cleanup(func() { close(leave) })
	hangsUp := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			err = conn.Close()
		}
		if err != nil {
			t.Error(err)
		}
	})
	secure := httptest.NewUnstartedServer(nil)
	secure.Config.ErrorLog = log.New(io.Discard, "", 0) // it would report the client that hangs up
	secure.StartTLS()
	t.Cleanup(secure.Close)
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := "http://user:s3cret@" + listener.Addr().String() + "/s3cret"
	_ = listener.Close()

	sender, impatient := senderFor(t, webhookpolicy.Config{}, ""), senderFor(t, webhookpolicy.Config{}, "")
	impatient.client.Timeout = 200 * time.Millisecond
	for _, tc := range []struct {
		webhook, reason string
		final           bool
	}{
		{silent.webhook(), "no answer in time", false},
		{hangsUp.webhook(), "the connection was closed without an answer", false},
		{gone, "connection refused", false},
		{strings.Replace(secure.URL, "https://", "https://user:s3cret@", 1), "the certificate was not accepted: ", false},
		{"http://%zz/s3cret", "the webhook is not a URL", true},
	} {
		recorded.Reset()
		from := sender
		if tc.webhook == silent.webhook() {
			from = impatient
		}
		failure := from.Send(context.Background(), owedTo(tc.webhook))
		if failure == nil || failure.Answered || failure.Final != tc.final || !strings.HasPrefix(failure.Reason, tc.reason) || strings.Contains(failure.Reason, "s3cret") {
			t.Errorf("%+v, want %q", failure, tc.reason)
			continue
		}
		span := recorded.GetSpans()
		if len(span) != 1 || span[0].Status.Code != codes.Error || span[0].Status.Description != failure.Reason || len(span[0].Events) != 0 {
			t.Errorf("%s: spans %+v", tc.reason, span)
		}
	}
}

// TestACutAttemptEndsAtOnce when the server stops.
func TestACutAttemptEndsAtOnce(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	hook := newReceiver(t, func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	began := time.Now()
	if failure := senderFor(t, webhookpolicy.Config{}, "").Send(ctx, owedTo(hook.webhook())); failure == nil || time.Since(began) > 4*time.Second {
		t.Fatalf("%+v after %s", failure, time.Since(began))
	}
}
