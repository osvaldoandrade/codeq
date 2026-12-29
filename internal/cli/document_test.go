package cli

import (
	"fmt"
	"strings"
	"testing"
)

// What a file says reaches the server as it is: with every digit of a number, and with a
// text that looks like something else as a text.
func TestWhatADocumentSays(t *testing.T) {
	for name, tc := range map[string]struct{ file, want string }{
		"numbers keep their digits":               {"[12345678901234567890, 1.10, 1e3, -0.0]", "[12345678901234567890,1.10,1e3,-0.0]"},
		"numbers that JSON writes in another way": {"[0x10, +1, .5]", "[16,1,0.5]"},
		"times are texts":                         {"{at: 2026-12-24T00:00:00Z, day: 2026-12-24}", `{"at":"2026-12-24T00:00:00Z","day":"2026-12-24"}`},
		"only true and false are not texts":       {`[true, no, on, "false"]`, `[true,"no","on","false"]`},
		"no value":                                {"a:\nb: ~\nc: null\nd: ''", `{"a":null,"b":null,"c":null,"d":""}`},
		"a text in quotes":                        {`["0 3 * * *", '7', "a\tb"]`, `["0 3 * * *","7","a\tb"]`},
		"a text of several lines":                 {"a: |\n  one\n  two\nb: >\n  three\n  four\n", `{"a":"one\ntwo\n","b":"three four\n"}`},
		"the fields keep their order":             {"b: 1\na: {d: 1, c: 2}", `{"b":1,"a":{"d":1,"c":2}}`},
		"empty collections":                       {"a: {}\nb: []", `{"a":{},"b":[]}`},
		"an alias is what it stands for":          {"a: &x {n: 1.10}\nb: [*x, *x]", `{"a":{"n":1.10},"b":[{"n":1.10},{"n":1.10}]}`},
		"an emoji by its number, as in JSON":      {`{"a": "\ud83d\ude00"}`, `{"a":"😀"}`},
		"no HTML of its own":                      {`{"a": "<b>&"}`, `{"a":"<b>&"}`},
	} {
		found, err := documents([]byte(tc.file))
		if err != nil || len(found) != 1 || string(found[0]) != tc.want {
			t.Errorf("%s: %q says %q (%v), want %s", name, tc.file, found, err, tc.want)
		}
	}
}

func TestTheDocumentsOfAFile(t *testing.T) {
	for name, tc := range map[string]struct{ file, want string }{
		"YAML":                      {"a: 1\n---\nb: 2\n", `{"a":1} {"b":2}`},
		"empty ones do not count":   {"---\n# nothing\n---\na: 1\n---\n---\n", `{"a":1}`},
		"JSON, one after the other": {`{"a": 1}{"b": 2}` + "\n" + `{"c": 3}`, `{"a":1} {"b":2} {"c":3}`},
		"JSON between separators":   {`{"a": 1}` + "\n---\n" + `{"b": 2}`, `{"a":1} {"b":2}`},
		"an empty file":             {"", ""},
		"a comment":                 {"# nothing\n", ""},
	} {
		found, err := documents([]byte(tc.file))
		all := make([]string, len(found))
		for i, document := range found {
			all[i] = string(document)
		}
		if got := strings.Join(all, " "); err != nil || got != tc.want {
			t.Errorf("%s: %q has %s (%v), want %s", name, tc.file, got, err, tc.want)
		}
	}
}

// What a document cannot say to the server is an error that names the place.
func TestADocumentThatCannotBeUsed(t *testing.T) {
	var endless strings.Builder // each field has the one before it ten times
	endless.WriteString("a: &a [x, x, x, x, x, x, x, x, x, x]\n")
	for name := 'b'; name <= 'g'; name++ {
		fmt.Fprintf(&endless, "%c: &%[1]c [%s*%c]\n", name, strings.Repeat("*"+string(name-1)+", ", 9), name-1)
	}
	for name, tc := range map[string]struct{ file, want string }{
		"a field twice":                {"a: 1\nb: 2\na: 3\n", "document 1: line 3: a is there twice"},
		"a field twice in JSON":        {`{"a": 1, "a": 2}`, "document 1: line 1: a is there twice"},
		"in the second document":       {"a: 1\n---\nb: {c: 1, c: 2}\n", "document 2: line 3: c is there twice"},
		"a merge":                      {"x: &x {a: 1}\ny:\n  <<: *x\n", "document 1: line 3: a merge of YAML (<<) cannot be used here"},
		"a number for a name":          {"1: a\n", "document 1: line 1: the name of a field has to be a text"},
		"a collection for a name":      {"? [a, b]\n: c\n", "document 1: line 1: the name of a field has to be a text"},
		"no number":                    {"a: .inf\n", "document 1: line 1: .inf has no JSON"},
		"bytes":                        {"a: !!binary aGk=\n", "document 1: line 1: a value with the tag !!binary cannot be used here"},
		"a tag of somebody":            {"a:\n  !Ref b\n", "document 1: line 2: a value with the tag !Ref cannot be used here"},
		"deeper than anybody can read": {strings.Repeat("[", deepest+2) + strings.Repeat("]", deepest+2), "document 1: line 1: the document is too deep or too large"},
		"an alias within itself":       {"a: &a\n  b: *a\n", "the document is too deep or too large"},
		"aliases without an end":       {endless.String(), "the document is too deep or too large"},
		"no YAML":                      {"a: [1\n", "document 1: yaml: line 1: did not find expected ',' or ']'"},
	} {
		if found, err := documents([]byte(tc.file)); err == nil || !strings.HasSuffix(err.Error(), tc.want) {
			t.Errorf("%s: %q says %q and the error is %v, want %s", name, tc.file, found, err, tc.want)
		}
	}
}
