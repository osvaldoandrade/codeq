package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// contentTar is the type of a backup, which can be larger than the memory.
const contentTar = "application/x-tar"

// asAdmin adds X-Role: ADMIN to the requests that it passes on.
type asAdmin struct{ next http.RoundTripper }

// RoundTrip sends a request.
func (t asAdmin) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Role", "ADMIN")
	return t.next.RoundTrip(r)
}

// wire carries the requests of a client to the server, one after the other. It keeps what
// the client does not return: the answer byte for byte, its status, and the name of the
// request in the log of the server.
type wire struct {
	next http.RoundTripper
	// repeated is told about a refusal when the client sends the request again.
	repeated func(refusal *exchange)
	// lost is called when so many requests in a row have found nobody.
	lost     func()
	patience int
	failed   int

	// sent counts the requests of the call that is under way, and last is the latest. shut
	// counts the ones for which the server has refused the connection.
	sent, shut int
	last       *exchange
}

// exchange is a request, and what came back for it.
type exchange struct {
	// node is the address that the request went to.
	node   string
	status int // 0 without an answer
	id     string
	// moved is the address that the server redirects to.
	moved string
	body  bytes.Buffer
	// broken is why there is no answer, or only a part of one.
	broken error
}

// begin forgets the requests of the call before.
func (w *wire) begin(lost func()) {
	w.lost, w.failed, w.sent, w.shut, w.last = lost, 0, 0, 0, nil
}

// RoundTrip sends a request.
func (w *wire) RoundTrip(r *http.Request) (*http.Response, error) {
	if w.last.refused() {
		w.repeated(w.last)
	}
	e := &exchange{node: r.URL.Scheme + "://" + r.URL.Host}
	w.last = e
	w.sent++
	resp, err := w.next.RoundTrip(r)
	if err != nil {
		w.breaks(e, err)
		return nil, err
	}
	w.failed = 0
	e.status, e.id, e.moved = resp.StatusCode, resp.Header.Get("X-Request-Id"), movedTo(r, resp)
	if resp.Header.Get("Content-Type") != contentTar {
		resp.Body = &recorded{ReadCloser: resp.Body, wire: w, of: e}
	}
	return resp, nil
}

// movedTo returns the address that a server redirects its clients to. A redirect to
// something else than the same route is none.
func movedTo(r *http.Request, resp *http.Response) string {
	to, err := resp.Location()
	if err != nil {
		return ""
	}
	address, same := strings.CutSuffix(to.Scheme+"://"+to.Host+to.EscapedPath(), r.URL.EscapedPath())
	if !same {
		return ""
	}
	return address
}

// breaks notes that a request has ended without an answer.
func (w *wire) breaks(e *exchange, err error) {
	e.broken = err
	if _, refused := errors.AsType[*turnedAway](err); refused {
		w.shut++
	}
	if w.failed++; w.failed == w.patience {
		w.lost()
	}
}

// shutOut reports whether the server has refused each connection of the call. Then it knows
// nothing of the request.
func (w *wire) shutOut() bool { return w.sent > 0 && w.shut == w.sent }

// recorded is the body of an answer.
type recorded struct {
	io.ReadCloser
	wire *wire
	of   *exchange
}

func (b *recorded) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.of.body.Write(p[:n])
	if err != nil && !errors.Is(err, io.EOF) {
		b.wire.breaks(b.of, err)
	}
	return n, err
}

// refused reports whether the server has answered, and not with what it was asked for.
func (e *exchange) refused() bool {
	return e != nil && e.status >= http.StatusMultipleChoices
}

// refusal returns what the server says about a request that it has refused, with its
// code. Something else than codeQ has none.
func (e *exchange) refusal() string {
	var said domain.Error
	if json.Unmarshal(e.body.Bytes(), &said) != nil || said.Code == "" {
		return "HTTP " + strconv.Itoa(e.status) + " " + http.StatusText(e.status)
	}
	return said.Error()
}
