package leaderforward

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/download"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Bounded values of the result label of codeq_leader_forward_total.
const (
	resultOK                  = "ok"
	resultUpstreamUnavailable = "upstream_unavailable"
	resultLoop                = "loop"
	resultUnconfigured        = "unconfigured"
	resultNoLeader            = "no_leader"
	resultTooLarge            = "body_too_large"
	resultTimeout             = "timeout"
	resultCanceled            = "canceled"
	resultError               = "error"
	resultRedirect            = "redirect_refused"
	resultInterrupted         = "interrupted"
	resultDisabled            = "disabled"

	logEvent          = "codeq_leader_forward"
	maxLoggedValueLen = 256
	unknownRoute      = "unknown"

	headerAuthorization = "Authorization"
	headerContentType   = "Content-Type"
	headerRole          = "X-Role"
)

// forwardedRequestHeaders are the request headers sent to the leader as they
// came. Authorization and the dev-only X-Role are the leader's authentication
// input, and X-Worker-Id names the worker the request is from. newRequest adds
// X-Request-Id, which keeps one correlation ID across both hops, and the trace
// context, so that a task created through a follower keeps the trace of its
// producer. No other header is sent.
var forwardedRequestHeaders = []string{headerAuthorization, headerContentType, headerRole, "X-Worker-Id"}

// relayedResponseHeaders are the only leader response headers copied back.
var relayedResponseHeaders = []string{headerContentType, "Retry-After", "WWW-Authenticate"}

// forward applies the loop, target and size rules, then relays. It returns nil when it
// has answered the request. Otherwise nothing of the request was written, and another
// leader can take it: forward has answered nothing then, and returns the function that
// refuses the request.
//
// What is written from here on is the answer of the leader or of this package, so a
// held answer lets it pass.
func (f *Forwarder) forward(c *gin.Context, st *requestState, target string) (refuse func()) {
	st.release()
	switch {
	case c.GetHeader(HeaderForwarded) != "":
		f.refuse(c, resultLoop, target, nil)
	case target == "", target == f.peers()[f.selfID]:
		// This node knows no leader yet, or not yet that it does not lead any more.
		return func() { f.refuse(c, resultUnconfigured, target, nil) }
	case !f.allowedTarget(target):
		f.refuse(c, resultUnconfigured, target, nil)
	case st.overflow:
		f.answer(c, resultTooLarge, target, errTooLargeToForward, 0, nil)
	default:
		return f.relay(c, st, target)
	}
	return nil
}

func (f *Forwarder) relay(c *gin.Context, st *requestState, target string) (refuse func()) {
	start := time.Now()
	st.spendWait(start)
	timeout := f.timeout + st.longer + time.Duration(st.waitSeconds)*time.Second
	ctx, limit := withLimit(c.Request.Context(), timeout)
	defer limit.stop()
	st.limit = limit

	req, err := f.newRequest(ctx, c, st, target)
	if err != nil {
		f.refuse(c, resultError, target, err)
		return nil
	}
	goesOn := func() bool { return true }
	if st.claims {
		goesOn = context.AfterFunc(f.claimsUntil, func() { limit.cancel(nil) })
	}
	resp, sent, err := f.send(req)
	waited := goesOn()
	if err != nil {
		result := classify(c.Request.Context(), ctx)
		if !waited && result != resultCanceled {
			f.noTask(c, target, time.Since(start))
			return nil
		}
		if sent {
			f.ambiguous(c, result, target, time.Since(start), err)
			return nil
		}
		return func() { f.refuse(c, result, target, err) }
	}
	defer func() { _ = resp.Body.Close() }()
	return f.relayResponse(c, st, resp, target, start)
}

// noTask answers a claim that this node has passed on and does not wait for any more. The
// leader sees that nobody waits, and gives back a task that it has just handed out.
func (f *Forwarder) noTask(c *gin.Context, target string, elapsed time.Duration) {
	c.Status(http.StatusNoContent)
	c.Writer.WriteHeaderNow()
	f.record(c, resultCanceled, target, http.StatusNoContent, elapsed, context.Cause(f.claimsUntil))
}

// limit bounds the time of a forward. Unlike the deadline of a context it can
// be moved.
type limit struct {
	timer  *time.Timer
	cancel context.CancelCauseFunc
}

// withLimit returns a context that ends after d, unless the limit moves.
func withLimit(parent context.Context, d time.Duration) (context.Context, *limit) {
	ctx, cancel := context.WithCancelCause(parent)
	return ctx, &limit{cancel: cancel, timer: time.AfterFunc(d, func() { cancel(context.DeadlineExceeded) })}
}

// move lets the context end after d from now, if it has not ended yet.
func (l *limit) move(d time.Duration) { l.timer.Reset(d) }

// lift lets the context go on without a limit until move sets another.
func (l *limit) lift() { l.timer.Stop() }

func (l *limit) stop() {
	l.lift()
	l.cancel(nil)
}

// streamBuffer is how much of the answer to a Stream route is held.
const streamBuffer = 64 << 10

// relayBody copies the body of the leader's answer to the client. It has what
// is left of the time of the request, and on a Stream route as long as it takes.
func relayBody(c *gin.Context, st *requestState, body io.Reader) error {
	if st.idle == 0 {
		_, err := io.Copy(c.Writer, body)
		return err
	}
	return download.Send(c.Request.Context(), c.Writer, st.idle, func(out io.Writer) error {
		_, err := io.CopyBuffer(out, &patientReader{r: body, limit: st.limit, idle: st.idle}, make([]byte, streamBuffer))
		return err
	})
}

// patientReader gives the leader idle for every read. Between two reads the
// time belongs to the client, whose writes have a limit of their own.
type patientReader struct {
	r     io.Reader
	limit *limit
	idle  time.Duration
}

func (p *patientReader) Read(b []byte) (int, error) {
	p.limit.move(p.idle)
	defer p.limit.lift()
	return p.r.Read(b)
}

// send performs the forward and reports whether the request was sent: the
// transport accepted every request byte for writing (httptrace WroteRequest
// without error). From then on the leader may have applied the request, so
// a failure is ambiguous. Up to the transport's final write buffer (4 KiB)
// may still be unflushed at that point; that case is treated as sent (fail
// closed). Before it (dial, TLS, connection refused, a leader that stops
// reading mid-body) the leader cannot hold a complete request and the
// answer stays a retryable 503.
func (f *Forwarder) send(req *http.Request) (*http.Response, bool, error) {
	var sent atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				sent.Store(true)
			}
		},
	}
	resp, err := f.client.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	return resp, sent.Load(), err
}

// errPeerUsesTLS is why a peer did not take a plaintext request.
var errPeerUsesTLS = errors.New("the leader uses TLS, and raft.peerHTTPAddrs has an http:// address for it")

// refusedPlaintext reports whether the answer comes from net/http and not from
// a handler: a listener with TLS ends a plaintext request with a 400 in
// HTTP/1.0, which no handler of the server writes. The request was not even
// read, so the client must not take that 400 for the verdict on it.
func refusedPlaintext(target string, resp *http.Response) bool {
	return resp.StatusCode == http.StatusBadRequest && !resp.ProtoAtLeast(1, 1) && strings.HasPrefix(target, "http://")
}

// maxRefusal is more than a node writes to say that it does not lead.
const maxRefusal = 4096

// relayResponse copies the leader's answer, refusing any 3xx. When the node says that it
// does not lead, relayResponse returns the function that copies its answer.
func (f *Forwarder) relayResponse(c *gin.Context, st *requestState, resp *http.Response, target string, start time.Time) (refuse func()) {
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRefusal))
		f.refuse(c, resultRedirect, target, nil)
		return nil
	}
	if refusedPlaintext(target, resp) {
		f.refuse(c, resultError, target, errPeerUsesTLS)
		return nil
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		answer, err := io.ReadAll(io.LimitReader(resp.Body, maxRefusal))
		if err == nil && domain.CodeOf(answeredError(target, resp, answer)) == domain.ErrLeaderUnavailable.Code {
			return func() { f.copyResponse(c, st, resp, bytes.NewReader(answer), target, start) }
		}
		f.copyResponse(c, st, resp, io.MultiReader(bytes.NewReader(answer), resp.Body), target, start)
		return nil
	}
	f.copyResponse(c, st, resp, resp.Body, target, start)
	return nil
}

func (f *Forwarder) copyResponse(c *gin.Context, st *requestState, resp *http.Response, body io.Reader, target string, start time.Time) {
	c.Set(relayedKey, true)
	for _, name := range relayedResponseHeaders {
		if v := resp.Header.Get(name); v != "" {
			c.Writer.Header().Set(name, v)
		}
	}
	c.Writer.WriteHeader(resp.StatusCode)
	copyErr := relayBody(c, st, body)
	result := resultOK
	if resp.StatusCode == http.StatusServiceUnavailable {
		result = resultUpstreamUnavailable
	}
	if copyErr != nil {
		result = resultError
	}
	f.record(c, result, target, resp.StatusCode, time.Since(start), copyErr)
	c.Abort()
}

// relayedKey is set on a request that the leader answered.
const relayedKey = "codeq.leaderforward.relayed"

// Relayed reports whether the answer of the request is the one that the leader
// gave. The leader then ran the whole request, and whatever a request leaves
// behind besides its answer is on its side.
func Relayed(c *gin.Context) bool { return c.GetBool(relayedKey) }

func (f *Forwarder) newRequest(ctx context.Context, c *gin.Context, st *requestState, target string) (*http.Request, error) {
	st.nameMessage()
	var body io.Reader = http.NoBody
	if len(st.body) > 0 {
		body = bytes.NewReader(st.body)
	}
	req, err := http.NewRequestWithContext(ctx, c.Request.Method, targetURL(target, c.Request.URL), body)
	if err != nil {
		return nil, err
	}
	for _, name := range forwardedRequestHeaders {
		if v := c.GetHeader(name); v != "" {
			req.Header.Set(name, v)
		}
	}
	if id := c.GetString("request_id"); id != "" {
		req.Header.Set("X-Request-Id", id)
	}
	tracing.InjectHeaders(ctx, req.Header)
	req.Header.Set(HeaderForwarded, "1")
	return req, nil
}

func classify(parent, ctx context.Context) string {
	switch {
	case parent.Err() != nil:
		return resultCanceled
	case errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		return resultTimeout
	default:
		return resultError
	}
}

// errTooLargeToForward refuses a request that must be forwarded and has a
// body larger than MaxBodyBytes.
var errTooLargeToForward = domain.ErrPayloadTooLarge.Withf("the request body is over the %d bytes a follower forwards to the leader", MaxBodyBytes)

// ambiguous answers a forward that failed after the whole request was sent:
// the leader may already have applied it, so the answer never invites a
// blind retry (no Retry-After). A timeout gives 504 leader_forward_timeout;
// any other post-send failure (connection reset, leader lost) gives 502
// leader_forward_interrupted. A client retries only with an idempotency key
// or after reading the task state.
func (f *Forwarder) ambiguous(c *gin.Context, result, target string, elapsed time.Duration, cause error) {
	refusal := domain.ErrLeaderForwardInterrupted
	switch result {
	case resultTimeout:
		refusal = domain.ErrLeaderForwardTimeout
	case resultError:
		result = resultInterrupted
	}
	f.answer(c, result, target, refusal, elapsed, cause)
}

// refuse writes 503 leader_unavailable with Retry-After: 1. It is used only
// when the leader cannot have applied the request: no leader, loop,
// unconfigured target, or a failure before the request was fully sent
// (dial, connect, write). The log names the cause, nil for a decision this
// node made by itself. It is safe on a nil Forwarder.
func (f *Forwarder) refuse(c *gin.Context, result, target string, cause error) {
	f.answer(c, result, target, domain.ErrLeaderUnavailable, 0, cause)
}

// answer records a request this node answers itself and writes the answer, which
// names the message if the request publishes one.
func (f *Forwarder) answer(c *gin.Context, result, target string, refusal *domain.Error, elapsed time.Duration, cause error) {
	f.record(c, result, target, apierror.Status(refusal.Code), elapsed, cause)
	var message gin.H
	if st := stateFrom(c); st != nil {
		message = MessageField(st.messageID)
	}
	apierror.Write(c, refusal, message)
}

// record increments the metric and writes at most one log line. The line
// never contains the Authorization header, the body or any token.
func (f *Forwarder) record(c *gin.Context, result, target string, status int, elapsed time.Duration, cause error) {
	route := c.FullPath()
	if route == "" {
		route = unknownRoute
	}
	metrics.LeaderForwardTotal.WithLabelValues(route, result).Inc()
	logger := slog.Default()
	if f != nil && f.logger != nil {
		logger = f.logger
	}
	level := slog.LevelWarn
	if result == resultOK {
		level = slog.LevelDebug
	}
	attrs := []any{
		"event", logEvent,
		"route", route,
		"method", c.Request.Method,
		"result", result,
		"status", status,
		"leader", truncate(target),
		"requestId", truncate(c.GetString("request_id")),
		"durationMs", elapsed.Milliseconds(),
	}
	if cause != nil {
		attrs = append(attrs, "err", truncate(withoutURL(cause).Error()))
	}
	logger.Log(c.Request.Context(), level, "leader forward", attrs...)
}

// withoutURL returns what went wrong without the method and the URL that
// http.Client puts before it: a log line has the route, and the query is the
// client's.
func withoutURL(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		return failed.Err
	}
	return err
}

func truncate(s string) string {
	if len(s) > maxLoggedValueLen {
		return s[:maxLoggedValueLen]
	}
	return s
}
