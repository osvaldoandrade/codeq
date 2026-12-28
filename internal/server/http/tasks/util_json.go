package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
)

// nullPayload is the payload of an item of a batch that has none.
const nullPayload = "null"

// canonicalPayload is the payload of a create as it is stored: one JSON value
// without white space, with the keys of its objects sorted and its numbers as
// the producer wrote them. A float64 would change the last digits of a whole
// number above 2^53, which many IDs are.
func canonicalPayload(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return nullPayload, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", errInvalidPayload
	}
	if decoder.Decode(new(any)) != io.EOF {
		return "", errInvalidPayload
	}
	b, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// bindOptional reads the body of a request into req, as ShouldBindJSON does, and
// accepts a request without one, which means the default of each field.
func bindOptional(c *gin.Context, req any) error {
	if err := c.ShouldBindJSON(req); err != nil && !errors.Is(err, io.EOF) {
		return apierror.Body(err)
	}
	return nil
}

// bindResults reads a body that submits results into req, as ShouldBindJSON
// does, and leaves the numbers of a result as the worker wrote them.
func bindResults(c *gin.Context, req any) error {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.UseNumber()
	if err := decoder.Decode(req); err != nil {
		return err
	}
	return binding.Validator.ValidateStruct(req)
}
