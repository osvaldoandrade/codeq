package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	// warnEvery is how often the worker says that it gets no tasks.
	warnEvery = 3 * time.Second
	// longestRefusal is how much of a refusal the worker reads.
	longestRefusal = 64 << 10
)

// RoundTrip sends a request of the worker, and tells the user about a claim that fails. The
// client goes on by itself then and would say nothing. With --ack none the tasks stay
// claimed, so a request that gives one of them back is not sent.
func (w *worker) RoundTrip(r *http.Request) (*http.Response, error) {
	if w.keeps(r.URL) {
		return keptBack(r), nil
	}
	resp, err := w.wire.next.RoundTrip(r)
	if path.Base(r.URL.Path) != "claim" || r.Context().Err() != nil {
		return resp, err
	}
	switch {
	case err != nil:
		w.warnOf(nil, fmt.Sprintf("claim error: Post %q: %v", r.URL, err))
	case resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent:
		e := &exchange{status: resp.StatusCode, moved: movedTo(r, resp)}
		_, _ = io.Copy(&e.body, io.LimitReader(resp.Body, longestRefusal))
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(e.body.Bytes()))
		text := strings.TrimSpace(e.body.String())
		if e.moved != "" { // no other line says where to
			text = strings.TrimSpace(text + " " + e.advice(nil))
		}
		w.warnOf(e, fmt.Sprintf("claim denied (%d): %s", e.status, text))
	}
	return resp, err
}

// warnOf says why a claim has failed, unless the worker has said so a moment ago. refusal is
// the answer of the server, if there is one. It explains the error that ends the worker.
func (w *worker) warnOf(refusal *exchange, text string) {
	w.mu.Lock()
	w.wire.last = refusal
	quiet := time.Since(w.warned) <= warnEvery
	if !quiet {
		w.warned = time.Now()
	}
	w.mu.Unlock()
	if !quiet {
		w.line("%s %s", w.warn("[WARN]"), printable(text))
	}
}

// keep notes that a task stays claimed.
func (w *worker) keep(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.kept[url.PathEscape(id)] = true
}

// keeps reports whether a request gives back a task that stays claimed.
func (w *worker) keeps(u *url.URL) bool {
	id := path.Base(path.Dir(u.EscapedPath()))
	w.mu.Lock()
	defer w.mu.Unlock()
	kept := w.kept[id]
	delete(w.kept, id)
	return kept
}

// keptBack returns the good answer to a request that is not sent.
func keptBack(r *http.Request) *http.Response {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusNoContent, Status: "204 No Content", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: http.NoBody, Request: r,
	}
}
