//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/bytedance/sonic"
	"github.com/gin-gonic/gin"

	// What the links name.
	_ "github.com/osvaldoandrade/codeq/internal/core/fanout"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	_ "github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	_ "github.com/osvaldoandrade/codeq/internal/server/http/tasks"
	_ "github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/domain"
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
		Name: "json.result", In: "body", Out: "answered stored",
		From: "internal/server/http/tasks.bindResults for the body of a request, internal/services.validateOutcome, and the encoders of records",
		Do:   jsonResult,
	},
	{
		Name: "json.result_grpc", In: "result_json", Out: "answered stored",
		From: "internal/server/grpc/worker.resultJSON and errInvalidResultJSON for a result of a stream, internal/services.validateOutcome, and the encoders of records",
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

// jsonResult reads the body of a request that brings a result.
func jsonResult(in Args) Answer {
	var request domain.SubmitResultRequest
	c := &gin.Context{Request: newRequest("POST", "/", http.Header{}, in.Bytes(0))}
	if err := bindResults(c, &request); err != nil {
		return refused(apierror.Body(err))
	}
	return finished(request)
}

// jsonResultOfStream reads the field result_json of an event.
func jsonResultOfStream(in Args) Answer {
	request := domain.SubmitResultRequest{Status: domain.StatusCompleted}
	if resultJSON.Unmarshal(in.Bytes(0), &request.Result) != nil {
		return refused(errInvalidResultJSON)
	}
	return finished(request)
}

// finished is the record of a result, as it is answered and as it is stored, unless the server
// does not take it or fails to write it.
func finished(request domain.SubmitResultRequest) Answer {
	if err := validateOutcome(request); err != nil {
		return refused(err)
	}
	record := domain.ResultRecord{TaskID: taskHeld, Status: request.Status, Result: request.Result, Error: request.Error, Artifacts: keptArtifacts(request.Artifacts), CompletedAt: theTime}
	if _, err := sonic.Marshal(record); err != nil {
		return refused(domain.ErrInternal)
	}
	stored, err := storedJSON.Marshal(record)
	if err != nil {
		panic(badQuestion(err.Error()))
	}
	return ok(encoded(record), stored)
}
