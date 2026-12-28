package scripted

import (
	"io"
	"net/http"
	"strings"
)

// RequestID is the ID that every answer of an HTTP has in the header X-Request-Id.
const RequestID = "r-1"

// HTTP is the HTTP API of a server whose part a test plays. It is the transport of a
// client, and answers a request, whose body it has read, with a status and a body.
type HTTP func(r *http.Request, body string) (status int, answer string)

// RoundTrip answers a request. It fails when the request has ended before that.
func (f HTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	status, answer := f(r, string(body))
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Header: http.Header{"X-Request-Id": {RequestID}}, Body: io.NopCloser(strings.NewReader(answer)), Request: r,
	}, nil
}
