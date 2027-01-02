# Findings

What was found in the Go server, or in how it can be compared, while porting it. Each entry says
what was done about it.

| Unit | Where | What | Done |
|---|---|---|---|
| http | `POST /v1/codeq/tasks/{id}/result` with a `result` that is no object | The message quotes the JSON library of Go and names a Go type: `json: cannot unmarshal number into Go struct field SubmitResultRequest.result of type map[string]interface {}` | The code and the status stay, the message has other words (ADR 0032) |
