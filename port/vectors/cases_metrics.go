//nolint:goconst // the cases are a table.
package main

import "math"

func metricCases() []question {
	questions := each("metric.list", false, true)
	for _, value := range []float64{0, math.Copysign(0, -1), 1, -1, 0.001, 0.25, 0.1, 1.0 / 3, 1e6, 1_000_001, 123456789, 1e20, 1e21, 1e-7, 1.5e300, 9007199254740993, math.NaN(), math.Inf(1), math.Inf(-1)} {
		questions = append(questions, ask("metric.text", "How many.", "render", value))
	}
	for _, text := range []string{"", "a b", `a"b\c`, "a\nb", "<é>&", "\ufffd"} {
		questions = append(questions, ask("metric.text", text, text, 1.5))
	}
	return append(questions, ask("metric.labels", 2, "render", "Render", "parse", "RENDER", "build", "parse", "Build"), ask("metric.labels", 0, "render"), ask("metric.labels", 9, "É", "é", "\xff", "\xfe", "\ufffd", ""))
}
