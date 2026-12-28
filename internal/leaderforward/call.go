package leaderforward

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// maxCallAnswer is far above what a node answers to a Call. An address that
// leads somewhere else must not make this node read without end.
const maxCallAnswer = 8 << 20

type callerKey struct{}

// WithCaller returns the context of a request for work in which this node asks
// other nodes something: Call tells them who sent the request, as a forwarded
// request does.
func WithCaller(c *gin.Context) context.Context {
	caller := http.Header{}
	for _, name := range forwardedRequestHeaders {
		if v := c.GetHeader(name); v != "" {
			caller.Set(name, v)
		}
	}
	if id := c.GetString("request_id"); id != "" {
		caller.Set("X-Request-Id", id)
	}
	return context.WithValue(c.Request.Context(), callerKey{}, caller)
}

// Call sends a request to the node at the base URL addr, for the caller of the
// context, and decodes the answer into out. in is the body, or nil. The request
// is marked like a forwarded one, so that node answers it itself or not at all.
//
// An error it answers with keeps its code and its message. A node that has not
// answered is a CallError. The context bounds the call.
func (f *Forwarder) Call(ctx context.Context, method, addr, path string, in, out any) error {
	req, err := newCall(ctx, method, strings.TrimSuffix(addr, "/")+path, in)
	if err != nil {
		return fmt.Errorf("call %s: %w", addr, err)
	}
	resp, sent, err := f.send(req)
	if err != nil {
		return &CallError{Addr: addr, Sent: sent, Cause: withoutURL(err)}
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxCallAnswer))
	if err != nil {
		return &CallError{Addr: addr, Sent: true, Cause: err}
	}
	if resp.StatusCode != http.StatusOK {
		return answeredError(addr, resp, answer)
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return &StrangeAnswerError{Addr: addr, Status: resp.Status}
	}
	return nil
}

func newCall(ctx context.Context, method, url string, in any) (*http.Request, error) {
	var body bytes.Buffer
	if in != nil {
		if err := json.NewEncoder(&body).Encode(in); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, &body)
	if err != nil {
		return nil, err
	}
	if caller, known := ctx.Value(callerKey{}).(http.Header); known {
		req.Header = caller.Clone()
	}
	req.Header.Set(headerContentType, "application/json")
	req.Header.Set(HeaderForwarded, "1")
	tracing.InjectHeaders(ctx, req.Header)
	return req, nil
}

// answeredError returns the error another node has answered with.
func answeredError(addr string, resp *http.Response, body []byte) error {
	var answered struct {
		Code    string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &answered); err != nil || answered.Code == "" {
		return &StrangeAnswerError{Addr: addr, Status: resp.Status}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		// This node has accepted the same credentials.
		answered.Message = addr + " does not accept the credentials of this request: " + answered.Message
	}
	return &domain.Error{Code: answered.Code, Message: answered.Message}
}

// CallError reports a node that has not answered a Call.
type CallError struct {
	Addr string
	// Sent says that the node may have got the request and carried it out.
	Sent  bool
	Cause error
}

func (e *CallError) Error() string { return fmt.Sprintf("%s has not answered: %v", e.Addr, e.Cause) }

// Unwrap gives the error the code domain.ErrOutcomeUnknown when the node may
// have carried the request out, and domain.ErrLeaderUnavailable otherwise.
func (e *CallError) Unwrap() error {
	if e.Sent {
		return domain.ErrOutcomeUnknown.Withf("%s", e.Error())
	}
	return domain.ErrLeaderUnavailable.Withf("%s", e.Error())
}

// StrangeAnswerError reports an answer that no node of a cluster gives: the
// address leads to something else, or to a proxy that has no node to ask.
type StrangeAnswerError struct {
	Addr   string
	Status string
}

func (e *StrangeAnswerError) Error() string {
	return fmt.Sprintf("%s answers %q and is no codeQ node, or something in front of one", e.Addr, e.Status)
}

// Unwrap gives the error the code domain.ErrFeatureUnavailable: the operator has
// to correct the address, or what stands before the node.
func (e *StrangeAnswerError) Unwrap() error {
	return domain.ErrFeatureUnavailable.Withf("%s", e.Error())
}
