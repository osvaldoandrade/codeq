//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"bytes"
	"encoding/json"

	"github.com/bytedance/sonic"

	// What the links name.
	_ "github.com/osvaldoandrade/codeq/internal/core/fanout"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	_ "github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	_ "github.com/osvaldoandrade/codeq/internal/server/http/tasks"
	_ "github.com/osvaldoandrade/codeq/internal/services"
)

var jsonOps = []Op{
	{
		Name: "json.payload", In: "raw", Out: "stored",
		From: "internal/server/http/tasks.canonicalPayload",
		Do:   func(in Args) Answer { return result(canonicalPayload(in.Bytes(0))) },
	},
	{
		Name: "json.same_payload", In: "left right", Out: "same",
		From: "internal/core/fanout.samePayload",
		Do:   func(in Args) Answer { return ok(samePayload(in.Text(0), in.Text(1))) },
	},
	{
		Name: "json.progress", In: "reported", Out: "value",
		From: "internal/core/task.ProgressValue",
		Do:   func(in Args) Answer { return result(coretask.ProgressValue(in.Bytes(0))) },
	},
	{
		Name: "json.text", In: "text", Out: "answered stored event",
		From: "encoding/json.Marshal, sonic.Marshal, and the encoder of internal/core/callback.Event.Body",
		Do:   jsonText,
	},
	{
		Name: "json.result", In: "raw", Out: "answered stored fits",
		From: "internal/server/http/tasks.bindResults, internal/services.fitsDouble, and the encoders of records",
		Do:   jsonResult,
	},
	{
		Name: "json.result_grpc", In: "raw", Out: "answered stored",
		From: "internal/server/grpc/worker.resultJSON and errInvalidResultJSON, and the encoders of records",
		Do:   jsonResultOfStream,
	},
	{
		Name: "json.number", In: "double", Out: "text",
		From: "encoding/json.Marshal of a float64",
		Do:   func(in Args) Answer { return result(json.Marshal(in.Float(0))) },
	},
}

// storedJSON is sonic.ConfigDefault, with which the tasks and the results are
// stored, and sorts the keys of a map. The server does not sort them, so the order
// of the metadata and of a result in the store is another one each time. Nothing
// reads the order, and an answer has to be the same each time.
var storedJSON = sonic.Config{SortMapKeys: true}.Froze()

// numbersJSON reads results as the storage and the worker stream do.
var numbersJSON = sonic.Config{UseNumber: true}.Froze()

// jsonText writes one string in the three ways that the server has.
func jsonText(in Args) Answer {
	stored, err := sonic.Marshal(in.Text(0))
	if err != nil {
		return refused(err)
	}
	return ok(encoded(in.Text(0)), stored, unescaped(in.Text(0)))
}

// unescaped is a value as the body of a callback has it: without the escapes for
// HTML.
func unescaped(value any) []byte {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		panic(badQuestion(err.Error()))
	}
	return bytes.TrimSuffix(body.Bytes(), []byte("\n"))
}

// jsonResult reads the field result of a request, and writes it into the store and
// into an answer.
func jsonResult(in Args) Answer {
	decoder := json.NewDecoder(bytes.NewReader(in.Bytes(0)))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		return refused(err)
	}
	stored, err := storedJSON.Marshal(value)
	if err != nil {
		return refused(err)
	}
	return ok(encoded(value), stored, fitsDouble(value))
}

func jsonResultOfStream(in Args) Answer {
	var value map[string]any
	if numbersJSON.Unmarshal(in.Bytes(0), &value) != nil {
		return refused(errInvalidResultJSON)
	}
	stored, err := storedJSON.Marshal(value)
	if err != nil {
		return refused(err)
	}
	return ok(encoded(value), stored)
}
