package ops

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// Args are the fields of a question. Each is a string of bytes: a number is
// written in decimal, a truth value as true or false, a time in RFC 3339 with up
// to nine digits of a second, and anything with parts as JSON.
type Args [][]byte

// badQuestion is what the methods of Args panic with.
type badQuestion string

// Bytes returns a field as it is.
func (a Args) Bytes(i int) []byte { return a[i] }

// Text returns a field as a string.
func (a Args) Text(i int) string { return string(a[i]) }

// Int returns a field that holds a whole number.
func (a Args) Int(i int) int { return int(a.Int64(i)) }

// Int64 is Int for a number of 64 bits.
func (a Args) Int64(i int) int64 {
	return number(a, i, func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) })
}

// Uint64 is Int for a number that is not negative.
func (a Args) Uint64(i int) uint64 {
	return number(a, i, func(s string) (uint64, error) { return strconv.ParseUint(s, 10, 64) })
}

// Float returns a field that holds a number with a fraction.
func (a Args) Float(i int) float64 {
	return number(a, i, func(s string) (float64, error) { return strconv.ParseFloat(s, 64) })
}

// Bool returns a field that holds true or false.
func (a Args) Bool(i int) bool { return number(a, i, strconv.ParseBool) }

// Time returns a field that holds a time.
func (a Args) Time(i int) time.Time {
	return number(a, i, func(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) })
}

// Seconds returns a field that holds a whole number of seconds.
func (a Args) Seconds(i int) time.Duration { return time.Duration(a.Int64(i)) * time.Second }

// Rest returns the fields from i on as strings.
func (a Args) Rest(i int) []string {
	rest := make([]string, 0, len(a)-i)
	for _, field := range a[i:] {
		rest = append(rest, string(field))
	}
	return rest
}

func number[T any](a Args, i int, parse func(string) (T, error)) T {
	value, err := parse(string(a[i]))
	if err != nil {
		panic(badQuestion(fmt.Sprintf("field %d: %v", i, err)))
	}
	return value
}

// decoded returns a field that holds JSON. The server reads most records this way, and a task
// and a result in ways of their own, which Args.task and Args.outcome have.
func decoded[T any](a Args, i int) T { return decodedBy[T](a, i, json.Unmarshal) }

func decodedBy[T any](a Args, i int, unmarshal func([]byte, any) error) T {
	var value T
	if err := unmarshal(a[i], &value); err != nil {
		panic(badQuestion(fmt.Sprintf("field %d: %v", i, err)))
	}
	return value
}

// optional is decoded for a field that may be empty.
func optional[T any](a Args, i int) *T {
	if len(a[i]) == 0 {
		return nil
	}
	value := decoded[T](a, i)
	return &value
}
