package differential

import (
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// difference says what differs. The class has no value in it that changes from run to run.
type difference struct{ class, detail string }

// inBody is the class of a difference between two bodies.
const inBody = "body"

// skipped are the headers that say how an answer travels and not what it is, and the
// clock of the HTTP library. Content-Length depends on the digits of a time.
var skipped = map[string]bool{"Date": true, "Content-Length": true, "Transfer-Encoding": true, "Connection": true}

// answers compares two answers: status, headers and body.
func (m *matcher) answers(a, b *answer) *difference {
	if b.failure != nil {
		return &difference{"no answer at all", b.failure.Error()}
	}
	if a.status != b.status {
		return &difference{fmt.Sprintf("status %d and %d", a.status, b.status), fmt.Sprintf("the reference answers %v\nand the server under test %v", a, b)}
	}
	if why := m.headers(a.header, b.header); why != "" {
		return &difference{"headers", why}
	}
	bodyA, bodyB := string(a.body), string(b.body)
	if a.status >= http.StatusBadRequest {
		bodyA, bodyB = withoutReason(bodyA, bodyB)
	}
	if why := m.text(bodyA, bodyB); why != "" {
		return &difference{inBody, fmt.Sprintf("%s\n  reference:  %s\n  under test: %s", why, short(bodyA, 1500), short(bodyB, 1500))}
	}
	return nil
}

func (m *matcher) headers(a, b http.Header) string {
	names := map[string]bool{}
	for name := range a {
		names[name] = true
	}
	for name := range b {
		names[name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if skipped[name] {
			continue
		}
		if why := m.text(strings.Join(a[name], "\n"), strings.Join(b[name], "\n")); why != "" {
			return name + ": " + why
		}
	}
	return ""
}

// reason is the text of a library about a body that it cannot read.
var reason = regexp.MustCompile(`("message":"invalid body: )(?:[^"\\]|\\.)*"`)

// withoutReason takes the words of the JSON library of Go out of an error answer, if the
// other server blames the body as well. ADR 0032 lets these words differ, and nothing else.
func withoutReason(a, b string) (withoutA, withoutB string) {
	if !reason.MatchString(a) || !reason.MatchString(b) {
		return a, b
	}
	const open = `${1}…"`
	return reason.ReplaceAllString(a, open), reason.ReplaceAllString(b, open)
}
