//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"math"
	"slices"
	"strings"
)

func jsonCases() []question {
	d := seeded(1)
	values := append(jsonValues(), some(400, func() string { return d.json(4) })...)
	return concat(
		each("json.payload", values...),
		each("json.payload", notJSON()...),
		each("json.progress", short(jsonValues())...),
		each("json.progress", short(notJSON())...),
		each("json.text", jsonTexts()...),
		each("json.number", jsonDoubles()...),
		resultCases(),
		samePayloadCases(),
	)
}

// jsonValues are values that have shown, or could show, a difference between two
// implementations. The first ones are the seeds of FuzzCanonicalPayload.
func jsonValues() []string {
	return []string{
		`{"large":9007199254740993}`, `[0.1234567890123456789,9223372036854775807]`, `true`, `null`, `{`, `{} {}`,
		``, ` `, `false`, `0`, `-0`, `-0.0`, `0e0`, `0E+0`, `1`, `-1`, `10`, `1.0`, `1.50`, `1e5`, `1E5`, `1e+5`, `1e-5`, `1.5E-07`,
		`9007199254740993`, `18446744073709551616`, `123456789012345678901234567890`, `1e400`, `-1e400`, `1e-400`,
		`3.141592653589793238462643383279`, `""`, `"a"`, `" a "`, `"\u0041"`, `"\/"`, `"/"`, `"\\"`, `"\""`, `"\b\f\n\r\t"`,
		`"\u0000\u0001\u001f"`, "\"\u007f\"", "\"\u0080\"", `"<script>&amp;</script>"`, `"\u003c"`, "\"\u2028\u2029\"", `"\u2028"`,
		`"é"`, `"\u00e9"`, `"\u00E9"`, `"日本語"`, `"😀"`, `"\ud83d\ude00"`, `"\uD83D\uDE00"`,
		`"\ud83d"`, `"\ude00"`, `"\ud83dx"`, `"\ud83d\u0041"`, `"\ud83d\ud83d\ude00"`, `"\udc00\ud800"`, `"\ud800\n"`, `"\ud800\\"`,
		"\"\ufffd\"", "\"\ufeff\"", "\"\xff\"", "\"a\xc3\"", "\"\xc3\x28\"", "\"\xed\xa0\x80\"", "\"\xf0\x9f\x98\"", "\"\xc0\x80\"", "\"\xf4\x90\x80\x80\"",
		`[]`, `[ ]`, `{}`, "{\n}", ` [ 1 , 2 ] `, `[1,[2,[3,[]]]]`, `{"b":1,"a":2}`, `{"a":1,"a":2}`, `{"a":{"x":1},"a":{"y":2}}`,
		`{"":1}`, `{"é":1,"e":2,"z":3,"É":4}`, `{"a":1,"A":2,"aa":3,"B":4,"_":5,"1":6}`, `{"\u0061":1,"a":2}`,
		"{\"\xff\":1,\"\xfe\":2}", `{"\ud800":1,"\udfff":2}`, `{"😀":1,"\uffff":2,"\ue000":3}`, `{"<":1,"&":2}`, `{"10":1,"9":2,"1":3}`,
		`[{"b":[{"d":1,"c":2}],"a":null}]`, "\ufeff{}", "\t\n\r 1",
		strings.Repeat("[", 10) + strings.Repeat("]", 10), nested(9999), nested(10000), nested(10001),
	}
}

// short are the texts without the ones that are nested very deep, which one operation is
// asked about.
func short(texts []string) []string {
	return slices.DeleteFunc(texts, func(text string) bool { return len(text) > 1000 })
}

func nested(depth int) string { return strings.Repeat("[", depth) + strings.Repeat("]", depth) }

// notJSON are texts that only look like a value.
func notJSON() []string {
	return []string{
		`tru`, `True`, `nul`, `nan`, `NaN`, `Infinity`, `-`, `+1`, `01`, `-01`, `1.`, `.5`, `1e`, `1e+`, `0x10`, `1_000`, `1 2`, `1,`, `,`,
		`"`, `"a`, `'a'`, `"\x"`, `"\u12"`, `"\u12g4"`, `"\U0041"`, "\"\n\"", "\"\t\"", "\"\x00\"", "\"\x1f\"", `"\`, `"\"`,
		`[`, `]`, `[1`, `[1,`, `[1,]`, `[,1]`, `[1 2]`, `[1}`, `{"a"}`, `{"a":}`, `{"a":1,}`, `{a:1}`, `{1:1}`, `{"a":1 "b":2}`, `{"a" 1}`, `{"a":1]`, `{]`,
		`{}{}`, `{}x`, `[] null`, `// a comment`, `1 // a comment`, `/* */ 1`, "\u00a01", "1\v", "1\f", "\x00", "1\x00", `null null`, "\xff",
		strings.Repeat("[", 10001),
	}
}

func jsonTexts() []string {
	d := seeded(2)
	texts := []string{"", "a", "<>&", "'", "\"\\/", "\x00\x01\x07\b\t\n\v\f\r\x1b\x1f", "\x7f", "\u0080\u009f\u00a0", "\u2028\u2029", "\u2027\u202a", "\ufeff", "\ufffd", "é日😀", "\xff", "a\xffb", "\xc3", "\xed\xa0\x80", "\xe2\x80"}
	return append(texts, some(120, func() string {
		return strings.Join(some(d.IntN(6), func() string {
			return pick(d, "a", "<", ">", "&", "\"", "\\", "\x00", "\x1f", "\b", "\f", "\n", "\x7f", "\xff", "\xe2\x80", "\u2028", "é", "😀", "\ufffd")
		}), "")
	})...)
}

func jsonDoubles() []float64 {
	d := seeded(3)
	doubles := []float64{
		0, math.Copysign(0, -1), 1, -1, 0.1, 0.5, 1.0 / 3, 100, 1e6, 123456789, 1e20, 1e21, 9.999999999999999e20, 1.5e21, 1e-6, 1e-7, 9.9e-7, 1.234e-5,
		math.MaxFloat64, math.SmallestNonzeroFloat64, 9007199254740992, 9007199254740993, math.MaxInt64, math.Pi, 1e100, 1e-100, 5e-324,
	}
	return append(doubles, some(60, func() float64 { return math.Ldexp(d.Float64()-0.5, d.IntN(160)-80) })...)
}

// resultCases are results in the body of a request and in an event of a stream.
func resultCases() []question {
	var questions []question
	// The store cannot write a result that is nested too deep. Where that begins depends on the
	// processor: there is a difference of one between the two that the server is built for.
	lists := func(depth int) string { return `{"a":` + nested(depth) + `}` }
	for _, result := range append(jsonObjects(), lists(200), lists(4000), lists(4200), nestedObject(200), nestedObject(2000), nestedObject(2100)) {
		questions = append(questions, ask("json.result", `{"status":"COMPLETED","result":`+result+`}`), ask("json.result_grpc", result))
	}
	for _, body := range []string{
		``, ` `, `null`, `{}`, `[]`, `{"status":""}`, `{"status":"completed"}`, `{"status":"PENDING"}`, `{"status":5}`, `{"STATUS":"COMPLETED"}`, `{"status":"COMPLETED"}`, ` {"status":"COMPLETED"} x`, `{"status":"COMPLETED"}{"status":5}`, `{"status":"COMPLETED","result":{"a":1} x}`,
		`{"status":"FAILED"}`, `{"status":"FAILED","error":" "}`, `{"status":"FAILED","error":"a\ud800<b>"}`, "{\"status\":\"FAILED\",\"error\":\"\xff\"}", `{"status":"CANCELLED","result":{"n":1e5}}`, `{"status":"COMPLETED","workerId":"w2","tenantId":"other","more":1}`,
		`{"status":"COMPLETED","artifacts":[{"name":"a","url":"https://x/?a&b"},{"name":"b"}]}`, `{"status":"COMPLETED","artifacts":[{"url":"https://x"}]}`, `{"status":"COMPLETED","artifacts":[]}`, `{"status":"COMPLETED","artifacts":{}}`,
	} {
		questions = append(questions, ask("json.result", body))
	}
	return questions
}

// nestedObject is an object in an object, and so on.
func nestedObject(depth int) string {
	return strings.Repeat(`{"a":`, depth-1) + "{}" + strings.Repeat("}", depth-1)
}

func jsonObjects() []string {
	d := seeded(4)
	objects := []string{
		`{"b":1,"a":9007199254740993}`, `{"n":12345678901234567890,"f":1.0,"e":1e21}`, `{"a":1e400}`, `{"a":[1,-1e400]}`, `{"a":{"b":1e309}}`, `{"a":1e308}`, `{"a":1.0}`, `{"a":"<&>"}`, `{}`, `null`,
		`[]`, `1`, `"a"`, `{"a":1,"a":2}`, `{"a":1`, `{"a":1} x`, `{"a":1}{"b":2}`, `{"a":{"z":1,"y":[{"b":1,"a":2}]}}`, `{"a":"é\u00e9"}`, `{"a":"\ud800"}`, ``, "{\"a\":\"\xff\"}", "{\"\xff\":\"\xe2\x80\"}",
	}
	return append(objects, some(60, func() string { return `{"k":` + d.json(3) + `,"a":` + d.json(2) + `}` })...)
}

func samePayloadCases() []question {
	var questions []question
	for _, pair := range [][2]string{
		{`{"a":1,"b":2}`, `{"b":2,"a":1}`}, {`1`, `1.0`}, {`1`, `1`}, {`"é"`, `"\u00e9"`}, {`x`, `x`}, {`x`, ` x`}, {`[1, 2]`, `[1,2]`}, {`{}`, `[]`}, {``, ``}, {``, `null`},
	} {
		questions = append(questions, ask("json.same_payload", pair[0], pair[1]))
	}
	return questions
}
