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
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// dialer connects. A node that is gone must not take long to be found out, because
// there can be another one.
var dialer = net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}

// maxErrorBody is how much of an error answer is read.
const maxErrorBody = 64 << 10

// Request is a request to the HTTP API.
type Request struct {
	Method string
	// Path begins after the base URL. Its segments are escaped.
	Path  string
	Query url.Values
	// Body is a JSON value, or nil.
	Body []byte
	// Wait is how long the server may take on purpose before it answers.
	Wait time.Duration
	// Download, if set, reads the body of a good answer while it arrives, in place of
	// Answer.Body. Such a request only reads. Once its answer has begun it is not sent
	// again, because Download has seen a part of it: the error is no Failure then.
	Download func(body io.Reader) error
	// Refused, if set, returns the error for an answer with this body, which can say more
	// than refusal, the error that it has otherwise.
	Refused func(refusal error, body []byte) error
}

// OnlyReads reports whether nobody asks if the request was applied.
func (r *Request) OnlyReads() bool { return r.Method == http.MethodGet || r.Download != nil }

// Answer is a good answer: one with a status of 2xx.
type Answer struct {
	// Node is the base URL of the node that has given it.
	Node   string
	Status int
	Header http.Header
	Body   []byte
}

// Decode reads the body into v. A number becomes a json.Number where the type of v
// leaves that open, because a float64 changes the last digits of a large one.
func (a *Answer) Decode(v any) error {
	decoder := json.NewDecoder(bytes.NewReader(a.Body))
	decoder.UseNumber()
	if err := decoder.Decode(v); err != nil {
		return fmt.Errorf("the answer is not the JSON that was expected: %w", err)
	}
	if decoder.More() {
		return errors.New("the answer is not the JSON that was expected: something follows it")
	}
	return nil
}

// HTTP sends requests to the HTTP API of a node.
type HTTP struct {
	nodes  *Addresses
	tokens *Tokens
	client http.Client
	// header goes with every request.
	header http.Header
	// silence is maxSilence, unless a test cannot wait for that.
	silence time.Duration
}

// NewHTTP returns an HTTP that uses transport for the nodes, whose addresses are base
// URLs.
func NewHTTP(transport http.RoundTripper, nodes *Addresses, tokens *Tokens, header http.Header) *HTTP {
	return &HTTP{nodes: nodes, tokens: tokens, header: header, silence: maxSilence, client: http.Client{
		Transport: transport,
		// The token is meant for the server in the settings, and not for the one
		// that an answer names.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Nodes returns the addresses.
func (h *HTTP) Nodes() *Addresses { return h.nodes }

// Try sends r once. A token that is refused is no answer yet when there is a source:
// then Try asks it for another one, and sends r again with that.
//
// The error is what the server has answered, a *domain.Error, or a *Failure, or that
// of the token source. After one that Passes, the next request goes to the next node.
func (h *HTTP) Try(ctx context.Context, r Request) (*Answer, error) {
	for first := true; ; first = false {
		token, err := h.tokens.Get(ctx)
		if err != nil {
			return nil, err
		}
		answer, err := h.send(ctx, token, r)
		if !errors.Is(err, domain.ErrUnauthorized) || !h.tokens.Refused(token) || !first {
			return answer, err
		}
	}
}

// Do sends r as Repeat does, until it has an answer.
func (h *HTTP) Do(ctx context.Context, r Request) (*Answer, error) {
	answer, err := Repeat(ctx, h.nodes, func() (*Answer, error) { return h.Try(ctx, r) })
	return answer, certain(r, err)
}

// certain returns the error of r. It leaves no doubt about a request that only reads.
func certain(r Request, err error) error {
	var failure *Failure
	if r.OnlyReads() && errors.As(err, &failure) {
		failure.Sent = false
	}
	return err
}

func (h *HTTP) send(ctx context.Context, token string, r Request) (*Answer, error) {
	node := h.nodes.Current()
	answer, err := h.exchange(ctx, node, token, r)
	if err != nil && ctx.Err() == nil && Passes(err) {
		h.nodes.Leave(node)
	}
	return answer, certain(r, err)
}

func (h *HTTP) exchange(ctx context.Context, node, token string, r Request) (*Answer, error) {
	e := newExchange(ctx, h.silence, r.Wait)
	defer e.end()
	req, err := h.request(e, node, token, r)
	if err != nil {
		return nil, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		// The error of the package net/http repeats the method and the URL.
		var wrapped *url.Error
		if errors.As(err, &wrapped) {
			err = wrapped.Err
		}
		return nil, e.failure(node, err)
	}
	defer resp.Body.Close()
	body := &tracked{Reader: resp.Body, moved: e.moved}
	if resp.StatusCode/100 != 2 {
		text, _ := io.ReadAll(io.LimitReader(body, maxErrorBody))
		err := refusal(node, resp, text)
		if r.Refused != nil {
			err = r.Refused(err, text)
		}
		return nil, err
	}
	answer := &Answer{Node: node, Status: resp.StatusCode, Header: resp.Header}
	if r.Download != nil {
		return answer, e.download(node, resp.Body, r.Download)
	}
	if answer.Body, err = io.ReadAll(body); err != nil {
		return nil, e.failure(node, err)
	}
	return answer, nil
}

func (h *HTTP) request(e *exchange, node, token string, r Request) (*http.Request, error) {
	target := node + r.Path
	if len(r.Query) > 0 {
		target += "?" + r.Query.Encode()
	}
	req, err := http.NewRequestWithContext(e.ctx, r.Method, target, nil)
	if err != nil {
		return nil, err
	}
	for name, values := range h.header {
		req.Header[name] = values
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if r.Body == nil {
		return req, nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = int64(len(r.Body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(&tracked{Reader: bytes.NewReader(r.Body), moved: e.moved}), nil
	}
	req.Body, _ = req.GetBody()
	return req, nil
}

// refusal returns the error for an answer that is not a good one.
func refusal(node string, resp *http.Response, body []byte) error {
	answered := &domain.Error{}
	if json.Unmarshal(body, answered) != nil || answered.Code == "" {
		return fromStranger(node, resp)
	}
	answered = identified(answered, resp.Header)
	answered.RetryAfter = retryAfter(resp.Header)
	// A later release may have a code that this one does not know. Its status says
	// that the server failed, and nothing says that the request was not applied.
	if resp.StatusCode >= http.StatusInternalServerError && answered.RetryAfter == 0 && !slices.Contains(domain.ErrorCodes(), answered.Code) {
		return &Failure{Sent: true, Err: answered}
	}
	return answered
}

// Refusal returns the error for a part of a request, such as one create of a batch, that the
// server has refused in a good answer.
func (a *Answer) Refusal(code, message string) error {
	return identified(&domain.Error{Code: code, Message: message}, a.Header)
}

// identified returns the error of an answer with the ID of the request.
func identified(refused *domain.Error, answer http.Header) *domain.Error {
	refused.RequestID = answer.Get("X-Request-Id")
	if refused.Code == domain.ErrInternal.Code && refused.RequestID != "" {
		// Only the log of the server says more, and this is where to look.
		refused.Message += " (request " + refused.RequestID + ")"
	}
	return refused
}

// fromStranger returns the error for an answer without a codeQ error in it. It comes
// from something between the client and the server, or from another server.
func fromStranger(node string, resp *http.Response) error {
	text := fmt.Sprintf("%s answered %s without an error of codeQ", node, resp.Status)
	switch status := resp.StatusCode; {
	case status == http.StatusUnauthorized:
		return identified(domain.ErrUnauthorized.Withf("%s", text), resp.Header)
	case status == http.StatusRequestEntityTooLarge:
		return identified(domain.ErrPayloadTooLarge.Withf("%s", text), resp.Header)
	case status == http.StatusTooManyRequests:
		limited := domain.ErrRateLimited.Withf("%s", text)
		limited.RetryAfter = retryAfter(resp.Header)
		return identified(limited, resp.Header)
	case status == http.StatusRequestTimeout, status >= http.StatusInternalServerError:
		return &Failure{Sent: true, Err: errors.New(text)}
	case status/100 == 3:
		return wrongAddress("%s; the client does not follow the redirect to %q", text, resp.Header.Get("Location"))
	default:
		return wrongAddress("%s; is that another server?", text)
	}
}

// retryAfter reads the header Retry-After, which has seconds or, from a proxy, a time.
func retryAfter(header http.Header) time.Duration {
	value := header.Get("Retry-After")
	if seconds, err := strconv.Atoi(value); err == nil {
		return max(0, time.Duration(seconds)*time.Second)
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(at))
	}
	return 0
}
