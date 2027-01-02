//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

func timeCases() []question {
	d := seeded(5)
	texts := append(timeTexts(), some(300, d.timeText)...)
	return concat(
		each("time.parse", texts...),
		each("time.read_json", quoted(texts)...),
		each("time.read_json", `null`, `1`, `true`, `{}`, `""`, `"2026-10-19T12:30:59\u005a"`, `"\u0032026-10-19T12:30:59Z"`, ` "2026-10-19T12:30:59Z" `),
		each("time.read_stored", quoted(timeTexts())...),
		each("time.read_stored", `null`, `1`, `""`, `"2026-10-19T12:30:59\u005a"`),
		writtenTimes(d),
		leaseTimes(d),
		each("time.of_score", "0", "1", "1700000000", "1700000000123", "9223372036854775807", "9223372036854775808", "18446744073709551615"),
	)
}

// timeTexts are texts at the edges of RFC 3339, and the seeds of
// FuzzCreateExpiryContext.
func timeTexts() []string {
	return []string{
		"", "2026-10-19T12:30:59.123456789Z", "2026-10-19T12:30:59-03:00", "bad", "0001-01-01T00:00:00Z", "2026-99-19T12:30:59Z",
		"2026-10-19T12:30:59Z", "2026-10-19T12:30:59+00:00", "2026-10-19T12:30:59-00:00", "2026-10-19T12:30:59.0Z", "2026-10-19T12:30:59.5Z",
		"2026-10-19T12:30:59.Z", "2026-10-19T12:30:59,5Z", "2026-10-19T12:30:59.1234567891Z", "2026-10-19T12:30:59.9999999999Z", "2026-10-19T12:30:59.000000000000000001Z",
		"2026-10-19t12:30:59Z", "2026-10-19T12:30:59z", "2026-10-19 12:30:59Z", "2026-10-19T12:30:59", "2026-10-19", "2026-10-19T12:30Z", "2026-10-19T12Z",
		"2026-10-19T12:30:59 Z", " 2026-10-19T12:30:59Z", "2026-10-19T12:30:59Z ", "2026-10-19T12:30:59ZZ", "2026-10-19T12:30:59Z+00:00", "2026-10-19T12:30:59+0000", "2026-10-19T12:30:59+00",
		"2026-10-19T24:00:00Z", "2026-10-19T23:59:60Z", "2026-10-19T12:60:59Z", "2026-10-19T12:30:61Z", "2026-02-29T00:00:00Z", "2024-02-29T00:00:00Z", "2026-02-30T00:00:00Z", "2026-04-31T00:00:00Z", "2026-00-10T00:00:00Z", "2026-10-00T00:00:00Z",
		"1900-02-29T00:00:00Z", "2000-02-29T00:00:00Z", "2026-1-19T12:30:59Z", "2026-10-9T12:30:59Z", "2026-10-19T1:30:59Z", "2026-10-19T12:3:59Z", "2026-10-19T12:30:5Z",
		"0000-01-01T00:00:00Z", "0000-01-01T00:00:00+23:59", "9999-12-31T23:59:59.999999999Z", "9999-12-31T23:59:59-23:59", "10000-01-01T00:00:00Z", "-001-01-01T00:00:00Z", "+2026-10-19T12:30:59Z", "26-10-19T12:30:59Z",
		"2026-10-19T12:30:59+23:59", "2026-10-19T12:30:59+24:00", "2026-10-19T12:30:59-24:00", "2026-10-19T12:30:59+12:60", "2026-10-19T12:30:59+05:45", "2026-10-19T12:30:59+5:45", "2026-10-19T12:30:59+05:4", "2026-10-19T12:30:59+05:45:00", "2026-10-19T12:30:59−03:00",
		"2026-10-19T12:30:59.Z", "2026-10-19T12:30:59.+00:00", "2026-10-19T12:30:59.5", "2026-10-19T12:30:59.5+", "2026-10-19T12:30:59.5x", "20261019T123059Z", "2026-W43-1T12:30:59Z", "2026-292T12:30:59Z",
		"2026/10/19T12:30:59Z", "2026-10-19T12.30.59Z", "1970-01-01T00:00:00Z", "1969-12-31T23:59:59.999999999Z", "Mon, 19 Oct 2026 12:30:59 GMT", "1700000000", "٢٠٢٦-10-19T12:30:59Z", "2026-10-19T12:30:59\x00Z", "2026-10-19T12:30:59\xff",
	}
}

func quoted(texts []string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = `"` + text + `"`
	}
	return out
}

// timeText is a time that is now and then out of its bounds, or not written in the
// way of RFC 3339.
func (d drawn) timeText() string {
	slip := func(usual, other string) string {
		if d.IntN(25) == 0 {
			return other
		}
		return usual
	}
	part := func(least, most int) int { return least + d.IntN(most-least+1) }
	text := fmt.Sprintf("%04d%s%02d-%02d%s%02d:%02d:%02d", pick(d, 2026, part(1, 9999), part(1900, 2100)), slip("-", "/"), part(1, pick(d, 12, 12, 13)), part(1, pick(d, 28, 31, 32)),
		slip("T", pick(d, "t", " ")), part(0, pick(d, 23, 23, 24)), part(0, pick(d, 59, 59, 60)), part(0, pick(d, 59, 59, 60)))
	if d.IntN(2) == 0 {
		text += slip(".", pick(d, ",", "")) + d.name("0123456789", pick(d, 3, 6, 9, 12))
	}
	return text + pick(d, "Z", "Z", slip("Z", "z"), "+", "-", "") + pick(d, "", "", fmt.Sprintf("%02d:%02d", part(0, 24), part(0, 60)))
}

// writtenTimes are times that are written, up to the years that JSON refuses.
func writtenTimes(d drawn) []question {
	var questions []question
	write := func(seconds int64, nanoseconds, offset int) {
		questions = append(questions, ask("time.write_json", seconds, nanoseconds, offset), ask("time.write_seconds", seconds, nanoseconds, offset))
	}
	for _, at := range []string{"0000-01-01T00:00:00Z", "0001-01-01T00:00:00Z", "9999-12-31T23:59:59Z", "1970-01-01T00:00:00Z", "2026-10-19T12:30:59Z"} {
		seconds := must(time.Parse(time.RFC3339, at)).Unix()
		for _, nanoseconds := range []int{0, 1, 10, 500_000_000, 123_000_000, 999_999_999} {
			write(seconds, nanoseconds, 0)
		}
		for _, offset := range []int{-10800, 19800, 20700, 86340, -86340, 3661, 86400, -86400, 30, -30, 59, -59, -60, -90, -3661} {
			write(seconds, 0, offset)
		}
		write(seconds-1, 999_999_999, 0)
		write(seconds+1, 0, 0)
	}
	for range 100 {
		write(d.Int64N(4e9)-5e8, pick(d, 0, d.IntN(1e9), d.IntN(1000)*1e6), pick(d, 0, 60*(d.IntN(2878)-1439)))
	}
	return questions
}

func leaseTimes(d drawn) []question {
	var questions []question
	ends := []string{
		"2026-10-19T12:30:59Z", "2026-10-19T12:30:59.000000001Z", "2026-10-19T12:30:59.5Z", "2026-10-19T12:30:59.999999999Z", "2026-12-31T23:59:59.1Z",
		"2026-10-19T12:30:59.5-03:00", "1969-12-31T23:59:59.5Z", "1970-01-01T00:00:00Z", "0001-01-01T00:00:00Z", "9999-12-31T23:59:59.5Z",
	}
	for range 60 {
		ends = append(ends, time.Unix(d.Int64N(4e9), pick(d, 0, d.Int64N(1e9))).UTC().Format(time.RFC3339Nano))
	}
	for _, end := range ends {
		questions = append(questions, ask("time.lease_text", end, false), ask("time.lease_text", end, true),
			ask("time.lease_end", end, "w1"), ask("time.whole_second", end), ask("time.score", end), ask("time.run_time", end, "2026-10-19T12:31:00Z"))
	}
	return append(questions, ask("time.lease_end", "", "w1"), ask("time.lease_end", "2026-10-19T12:30:59Z", ""), ask("time.lease_end", "bad", "w1"),
		ask("time.run_time", "2026-10-19T12:30:59Z", "2026-10-19T12:30:59Z"), ask("time.lease_end", strconv.Itoa(math.MaxInt32), "w1"))
}
