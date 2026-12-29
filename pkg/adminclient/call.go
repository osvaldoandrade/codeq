package adminclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// bulkTime is how long the server may work before it answers a request that is about
// many tasks or queues.
const bulkTime = 45 * time.Second

// call is a request of the client, and when it is sent again.
type call struct {
	remote.Request
	// err is why the request cannot be sent.
	err error
	// once says that the request does something each time it is applied. It is not sent
	// again when it may have been.
	once bool
	// waits, if set, reports whether the call waits for the end of a refusal, as every
	// call does when no node leads.
	waits func(refusal error) bool
}

// request returns a request for a route of the API. Its path is written as in
// api/openapi/codeq.v1.yaml, and the names take the places in braces.
func request(method, path string, names ...string) call {
	r := call{Request: remote.Request{Method: method, Query: url.Values{}}}
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		if !strings.HasPrefix(segment, "{") {
			continue
		}
		name := names[0]
		names = names[1:]
		// Such a name would lead to another route.
		if name == "" || name == "." || name == ".." {
			r.err = domain.ErrInvalidRequest.Withf("invalid '%s': %q is no name", strings.Trim(segment, "{}"), name)
		}
		segments[i] = url.PathEscape(name)
	}
	r.Path = strings.Join(segments, "/")
	return r
}

// with returns the request with a body.
func (r call) with(body any) call {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false) // "<" would become "\u003c" otherwise
	if err := encoder.Encode(body); err != nil && r.err == nil {
		r.err = domain.ErrInvalidRequest.Withf("the request has no JSON: %v", err)
	}
	r.Body = out.Bytes()
	return r
}

// where returns the request with a parameter, unless the value is that of one that is
// not set.
func (r call) where(name, value string) call {
	if value != "" {
		r.Query.Set(name, value)
	}
	return r
}

// page returns the request for a page of a list.
func (r call) page(limit int, cursor string) call {
	return r.where("limit", number(limit)).where("cursor", cursor)
}

// bulk returns the request as one that takes some of many tasks. A second one would take
// more than the caller wants, and count only its own.
func (r call) bulk() call {
	r.once, r.Wait = true, bulkTime
	return r
}

// The values of parameters.

func number(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func flag(set bool) string {
	if !set {
		return ""
	}
	return "true"
}

func moment(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// do sends a request until it is answered, and reads the answer into v. It does not look
// at the answer when v is nil.
func (c *Client) do(ctx context.Context, r call, v any) error {
	if r.err != nil {
		return named(r.err)
	}
	ctx, returned, err := c.life.Begin(ctx)
	if err != nil {
		return named(err)
	}
	defer returned()
	answer, err := c.send(ctx, r)
	if err != nil {
		return named(err)
	}
	if v == nil {
		return nil
	}
	if err := answer.Decode(v); err != nil {
		return named(&remote.Failure{Sent: !r.OnlyReads(), Err: fmt.Errorf("%s: %w", answer.Node, err)})
	}
	return nil
}

// fetch is do for an answer of type T.
func fetch[T any](ctx context.Context, c *Client, r call) (*T, error) {
	v := new(T)
	if err := c.do(ctx, r, v); err != nil {
		return nil, err
	}
	return v, nil
}

// send sends a request until the server has answered it for good. It gives up when no
// address answers.
func (c *Client) send(ctx context.Context, r call) (*remote.Answer, error) {
	nodes := c.api.Nodes()
	past, unanswered, unclear := remote.NewTries(nodes), 0, false
	for {
		answer, err := c.api.Try(ctx, r.Request)
		if err == nil {
			return answer, nil
		}
		verdict := r.judge(err)
		unclear = unclear || verdict == remote.Unclear
		if unanswered++; verdict == remote.Refused || verdict == remote.Later {
			unanswered = 0
		}
		// The first address gets a second try: the connection to it can be an old one that
		// the server has closed.
		again := unanswered <= nodes.Len() && r.again(verdict, err)
		if ctx.Err() == nil && !again {
			return nil, remote.Marked(err, unclear)
		}
		if err := past.Wait(ctx, err); err != nil {
			return nil, remote.Marked(err, unclear)
		}
	}
}

// judge returns the verdict on the error of a try. Nobody asks whether a request that
// only reads was applied, so it counts as one that was not.
func (r *call) judge(err error) remote.Verdict {
	verdict, _ := remote.Judge(err)
	if verdict == remote.Unclear && r.OnlyReads() {
		return remote.Unsent
	}
	return verdict
}

// again reports whether the request can be sent again after a try that failed with err.
func (r *call) again(verdict remote.Verdict, err error) bool {
	switch verdict {
	case remote.Unsent:
		return true
	case remote.Unclear:
		return !r.once
	default:
		return remote.NotHere(err) || r.waits != nil && r.waits(err)
	}
}

// walk returns the items of all pages of a list, beginning with the one at the cursor
// first. page returns the one at a cursor and the cursor of the next, which is empty
// when there is none.
func walk[T any](first string, page func(cursor string) (items []T, next string, err error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for cursor := first; ; {
			items, next, err := page(cursor)
			if err != nil {
				var none T
				yield(none, err)
				return
			}
			for _, item := range items {
				if !yield(item, nil) {
					return
				}
			}
			if next == "" {
				return
			}
			cursor = next
		}
	}
}
