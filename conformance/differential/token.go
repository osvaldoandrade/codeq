package differential

import (
	"strings"
	"time"
)

// tokenKind is a kind of text that a server chooses by itself.
type tokenKind int

const (
	cursorToken tokenKind = iota // "nextCursor":"…"
	timeToken                    // 2026-12-25T10:00:21.4Z
	eventToken                   // evt-0123456789abcdef-, in front of the ID of a task
	uuidToken
	requestToken // 32 digits in hexadecimal, as in X-Request-Id
)

// token is a place in a text where there is such a text.
type token struct {
	kind       tokenKind
	start, end int
}

const (
	cursorField = `"nextCursor":"`
	eventStart  = "evt-"
	uuidLength  = 36
	hashLength  = 16
	// hexIDLength is the length of the ID that a server gives to a request.
	hexIDLength = 32
)

// tokens finds the places. It is what a run spends most of its time with, so it is no
// regular expression.
func tokens(text string) []token {
	var found []token
	for at := 0; at < len(text); {
		kind, length := tokenAt(text, at)
		if length == 0 {
			at++
			continue
		}
		found = append(found, token{kind, at, at + length})
		at += length
	}
	return found
}

// tokenAt returns the token that starts at a place, and the length 0 if there is none. A
// token starts where a word does, and a cursor is taken as a whole before anything in it is.
func tokenAt(text string, at int) (kind tokenKind, length int) {
	rest := text[at:]
	switch {
	case strings.HasPrefix(rest, cursorField):
		if end := strings.IndexByte(rest[len(cursorField):], '"'); end >= 0 {
			return cursorToken, len(cursorField) + end + 1
		}
		return cursorToken, 0
	case !isHex(rest[0]) || at > 0 && isWord(text[at-1]):
		return cursorToken, 0
	case strings.HasPrefix(rest, eventStart):
		return eventToken, eventLength(rest)
	case isUUID(rest):
		return uuidToken, uuidLength
	case isRequestID(rest):
		return requestToken, hexIDLength
	}
	return timeToken, timeLength(rest)
}

func isRequestID(text string) bool {
	return hexRun(text) == hexIDLength && (len(text) == hexIDLength || !isWord(text[hexIDLength]))
}

// eventLength returns the length of what the ID of an event begins with, or 0.
func eventLength(text string) int {
	end := len(eventStart) + hashLength
	if hexRun(text[len(eventStart):]) == hashLength && end < len(text) && text[end] == '-' {
		return end + 1
	}
	return 0
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWord(c byte) bool { return isDigit(c) || c|0x20 >= 'a' && c|0x20 <= 'z' || c == '_' }

func hexRun(text string) int {
	n := 0
	for n < len(text) && isHex(text[n]) {
		n++
	}
	return n
}

// isUUID reports whether text starts with a UUID as RFC 9562 writes it, in lower case.
func isUUID(text string) bool {
	if len(text) < uuidLength {
		return false
	}
	for i := range uuidLength {
		switch i {
		case 8, 13, 18, 23:
			if text[i] != '-' {
				return false
			}
		default:
			if !isHex(text[i]) {
				return false
			}
		}
	}
	return strings.IndexByte("89ab", text[19]) >= 0
}

// timeLength returns the length of the RFC 3339 time that text starts with, or 0.
func timeLength(text string) int {
	const seconds = len("2026-12-25T10:00:21")
	if len(text) <= seconds || !isDigit(text[0]) || text[4] != '-' || text[10] != 'T' {
		return 0
	}
	end := seconds
	if text[end] == '.' {
		end++
		end += len(text[end:]) - len(strings.TrimLeft(text[end:], "0123456789"))
	}
	if strings.HasPrefix(text[end:], "Z") {
		end++
	} else {
		end += len("+00:00")
	}
	if end > len(text) {
		return 0
	}
	if _, err := time.Parse(time.RFC3339Nano, text[:end]); err != nil {
		return 0
	}
	return end
}
