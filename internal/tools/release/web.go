package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	// maxAnswer bounds what is read of one answer. The largest one is a page of
	// releases, each with its notes and its list of files.
	maxAnswer = 32 << 20
	// maxMessage bounds what an error repeats of an answer.
	maxMessage = 500
	// maxReads is how often a read is tried. With a first pause of two seconds
	// it bridges an outage of a minute.
	maxReads = 6
)

// web sends requests. A read that fails for a reason that may pass is tried
// again. A change is not: it may have been made although the answer was lost,
// so the next run looks at what is there and goes on from it.
type web struct {
	client *http.Client
	pause  time.Duration // before the second read; it doubles from there
}

// request is what web sends.
type request struct {
	method string
	url    string
	header http.Header
	body   io.Reader // nil for none
	size   int64     // of the body
}

// answer is an answer of a server that says success.
type answer struct {
	header http.Header
	body   []byte
}

// statusError is an answer of a server that does not say success.
type statusError struct {
	request string // the method and the URL
	status  int
	message string // what the server says about it
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s: %d %s: %s", e.request, e.status, http.StatusText(e.status), e.message)
}

// isMissing reports whether the server says that what was asked for is not
// there.
func isMissing(err error) bool {
	var refusal *statusError
	return errors.As(err, &refusal) && refusal.status == http.StatusNotFound
}

// mayPass reports whether the same request can have success later: there was no
// answer, or the server says that it is broken or has too much to do.
func mayPass(err error) bool {
	var refusal *statusError
	if !errors.As(err, &refusal) {
		return true
	}
	return refusal.status >= http.StatusInternalServerError || refusal.status == http.StatusTooManyRequests
}

// send sends a request, once.
func (w *web) send(ctx context.Context, r request) (*answer, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, r.body)
	if err != nil {
		return nil, err
	}
	req.Header = r.header
	req.ContentLength = r.size
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", r.method, r.url, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &statusError{
			request: r.method + " " + r.url,
			status:  resp.StatusCode,
			message: string(body[:min(len(body), maxMessage)]),
		}
	}
	if len(body) > maxAnswer {
		return nil, fmt.Errorf("%s %s: the answer is larger than %d bytes", r.method, r.url, maxAnswer)
	}
	return &answer{header: resp.Header, body: body}, nil
}

// read gets a resource.
func (w *web) read(ctx context.Context, url string, header http.Header) (*answer, error) {
	pause := w.pause
	for attempt := 1; ; attempt++ {
		got, err := w.send(ctx, request{method: http.MethodGet, url: url, header: header})
		if err == nil || attempt == maxReads || !mayPass(err) {
			return got, err
		}
		if sleep(ctx, pause) != nil {
			return nil, err
		}
		pause *= 2
	}
}

// decode reads an answer in JSON.
func decode(from *answer, into any) error {
	if err := json.Unmarshal(from.body, into); err != nil {
		return fmt.Errorf("an answer is not the JSON that was expected: %w", err)
	}
	return nil
}

// sleep waits, but not longer than the context lasts.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
