package task

import (
	"bytes"
	"encoding/json"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// MaxProgress is the longest progress value, in bytes and without the blanks
// between its parts. The value is a part of the stored task, which every report
// and every heartbeat write again, so it stays small.
const MaxProgress = 64 << 10

var (
	errNoProgress       = domain.ErrInvalidRequest.Withf("'progress' is required")
	errInvalidProgress  = domain.ErrInvalidRequest.Withf("'progress' is not one JSON value")
	errProgressTooLarge = domain.ErrPayloadTooLarge.Withf("the progress value is over the limit of %d bytes", MaxProgress)
)

// ProgressValue returns the value that a worker reports in the form in which the
// task keeps it: one JSON value without blanks. null counts as no value.
func ProgressValue(reported []byte) (json.RawMessage, error) {
	if len(reported) == 0 {
		return nil, errNoProgress
	}
	var kept bytes.Buffer
	if json.Compact(&kept, reported) != nil {
		return nil, errInvalidProgress
	}
	switch {
	case kept.String() == "null":
		return nil, errNoProgress
	case kept.Len() > MaxProgress:
		return nil, errProgressTooLarge
	}
	return kept.Bytes(), nil
}
