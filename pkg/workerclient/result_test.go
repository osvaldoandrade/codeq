package workerclient

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// What a handler returns wrongly becomes something that the server can store, and an
// error that says what was wrong.
func TestWhatAHandlerReturnsWrongly(t *testing.T) {
	type object struct{ N int }
	var nothing *object
	for name, c := range map[string]struct {
		result Result
		want   outcome
		err    string // nothing when there is no mistake
	}{
		"nothing at all":          {Result{}, outcome{kind: resultNackedWithBackoff, reason: errMissingResult.Error()}, "zero value"},
		"a nil pointer":           {Completed(nothing), outcome{kind: resultCompleted}, ""},
		"a nil map":               {Completed(map[string]any(nil)), outcome{kind: resultCompleted}, ""},
		"JSON of its own":         {Completed(json.RawMessage(`{"N":1}`)), outcome{kind: resultCompleted, body: []byte(`{"N":1}`)}, ""},
		"JSON that is broken":     {Completed(json.RawMessage(`{"N":`)), outcome{kind: resultFailed, reason: "the result was not stored: it cannot be encoded"}, "cannot be encoded"},
		"a text":                  {Completed("done"), outcome{kind: resultFailed, reason: "the result was not stored: it is not a JSON object but a string"}, "not a JSON object"},
		"a channel":               {Completed(make(chan int)), outcome{kind: resultFailed, reason: "the result was not stored: it cannot be encoded"}, "cannot be encoded"},
		"a list with a failure":   {FailedWith("no", []object{{1}}), outcome{kind: resultFailed, reason: "no; the result was not stored: it is not a JSON object but a []"}, "not a JSON object"},
		"no reason for a failure": {Failed(""), outcome{kind: resultFailed, reason: missingReason}, ""},
	} {
		got, err := c.result.outcome()
		if got.kind != c.want.kind || string(got.body) != string(c.want.body) || !strings.HasPrefix(got.reason, c.want.reason) {
			t.Errorf("%s: the server is told %+v, want %+v", name, got, c.want)
		}
		if (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: the error is %v, want %q", name, err, c.err)
		}
	}
}

// The text of an error can have bytes in it that are no text.
func TestAReasonThatIsNoText(t *testing.T) {
	if told, _ := Failed("no such file: \xff\xfe.csv").outcome(); told.reason != "no such file: \uFFFD.csv" {
		t.Errorf("the reason is %q", told.reason)
	}
}

// The text of an error can be longer than what the server takes.
func TestALongReason(t *testing.T) {
	const word = "größer " // whose umlauts have two bytes
	long := strings.Repeat(word, maxReason)
	for name, result := range map[string]Result{"nack": Nack(0, long), "failed": Failed(long), "defer": Defer(0, long), "failed with a bad result": FailedWith(long, 3)} {
		told, _ := result.outcome()
		if len(told.reason) > maxReason || len(told.reason) < maxReason-utf8.UTFMax || !utf8.ValidString(told.reason) {
			t.Errorf("%s: the reason has %d bytes, and is valid = %v", name, len(told.reason), utf8.ValidString(told.reason))
		}
	}
}
