package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/gin-gonic/gin"
)

// bindJSON decodes the request body into req and returns the size of the body:
// its Content-Length or, when the client sent none, the bytes read.
func bindJSON(c *gin.Context, req any) (int64, error) {
	if c.Request.ContentLength >= 0 {
		return c.Request.ContentLength, c.ShouldBindJSON(req)
	}
	body := &countedBody{ReadCloser: c.Request.Body}
	c.Request.Body = body
	err := c.ShouldBindJSON(req)
	return body.read, err
}

// countedBody counts the bytes read from a request body.
type countedBody struct {
	io.ReadCloser
	read int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)
	return n, err
}

// canonicalPayload preserves absolute-task numeric lexemes across HTTP ingress.
// Legacy requests retain the previous any/float64 normalization and hash.
func canonicalPayload(raw json.RawMessage, preserveNumbers bool) (string, error) {
	if len(raw) == 0 {
		raw = json.RawMessage("null")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if preserveNumbers {
		decoder.UseNumber()
	}
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	if preserveNumbers && value == nil {
		return "", errors.New("invalid 'payload'")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return "", errors.New("invalid 'payload'")
	}
	b, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
