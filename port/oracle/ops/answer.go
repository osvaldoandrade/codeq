package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Answer is what the server does with the input of a question. At most one of its
// fields is set.
type Answer struct {
	// Fields are the results, each a string of bytes as in Args.
	Fields [][]byte
	// Refusal says that the server returns an error.
	Refusal *Refusal
	// Panic is the text of a panic.
	Panic string
}

// Refusal is an error of the server.
type Refusal struct {
	// Code is the error code that a client gets, and empty for an error that no
	// client ever sees as it is.
	Code string
	// Message is the text for the client, and that of the error without a code.
	Message string
	// Field is the field of the request that the refusal names, if it does.
	Field string
}

// ok is an answer with results.
func ok(values ...any) Answer {
	fields := make([][]byte, len(values))
	for i, value := range values {
		fields[i] = field(value)
	}
	return Answer{Fields: fields}
}

// result is the answer of a function that returns a value and an error.
func result(value any, err error) Answer {
	if err != nil {
		return refused(err)
	}
	return ok(value)
}

// accepted is the answer of a function that only returns an error.
func accepted(err error) Answer {
	if err != nil {
		return refused(err)
	}
	return ok()
}

func refused(err error) Answer {
	refusal := Refusal{Message: err.Error()}
	var declared *domain.Error
	if errors.As(err, &declared) {
		told := domain.AsError(err)
		refusal.Code, refusal.Message = told.Code, told.Message
	}
	var named interface{ InvalidField() string }
	if errors.As(err, &named) {
		refusal.Field = named.InvalidField()
	}
	return Answer{Refusal: &refusal}
}

func field(value any) []byte {
	switch v := value.(type) {
	case []byte:
		return v
	case string:
		return []byte(v)
	case bool:
		return strconv.AppendBool(nil, v)
	case float64:
		return strconv.AppendFloat(nil, v, 'g', -1, 64)
	case time.Time:
		return v.AppendFormat(nil, time.RFC3339Nano)
	case time.Duration:
		return strconv.AppendInt(nil, int64(v), 10)
	case json.RawMessage:
		return v
	default:
		return fmt.Append(nil, v)
	}
}

// encoded is a value as encoding/json writes it. Only values that it can write
// are given to it.
func encoded(value any) []byte {
	text, err := json.Marshal(value)
	if err != nil {
		panic(badQuestion(err.Error()))
	}
	return text
}
