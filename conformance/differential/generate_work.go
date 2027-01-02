package differential

import (
	"fmt"
	"net/http"
)

func (g *generator) claimFields() fields {
	f := fields{}
	commands := make([]string, one(g, 1, 1, 1, 2, 2, 3))
	for i := range commands {
		command := g.command()
		if len(g.filled) > 0 && g.chance(75) {
			command = one(g, g.filled...)
		}
		commands[i] = quoted(command)
	}
	g.some(&f, 98, "commands", list(commands), list(commands), list(commands), list(commands), list(commands), list(commands), list(commands), list(commands),
		beyond, "[]", null, `["render","render"]`, `["nowhere"]`, `["a b"]`, `[""]`, `["RENDER","`+tenantB+`.orders"]`)
	g.some(&f, 30, "leaseSeconds", around(g.profile.leaseSeconds, "600", "600", "3600", "0", beyond, "-1")...)
	g.some(&f, 5, "waitSeconds", "0", beyond, "-1")
	return f
}

func (g *generator) worker() string {
	return one(g, worker, worker, worker, worker, worker, worker, worker, second, second, second, narrow, foreign)
}

func (g *generator) claim() {
	if g.chance(3) {
		g.add(Op{As: g.worker(), Method: http.MethodPost, Path: base + claimPath})
		return
	}
	if g.chance(40) { // about so many of them find a task
		g.hands++
	}
	g.call(g.worker(), http.MethodPost, claimPath, g.claimFields())
}

func (g *generator) claimBatch() {
	f := g.claimFields()
	g.some(&f, 97, "count", around(g.profile.claimBatch, "1", "2", "2", beyond, "0", "-1")...)
	g.call(g.worker(), http.MethodPost, "/tasks/claim/batch", f)
}

// inHand names a task for a worker to report on. Most of them are held by the one who asks.
func (g *generator) inHand() string {
	n := g.rng.IntN(8)
	mine := fmt.Sprintf("{{mine:%d}}", n)
	return one(g, mine, mine, mine, mine, mine, mine, mine, fmt.Sprintf("{{held:%d}}", n), fmt.Sprintf("{{claimed:%d}}", n), fmt.Sprintf("{{created:%d}}", n))
}

// ending says that a report gives the task out of the hands of its worker.
func (g *generator) report(what string, ending bool, body fields) {
	if g.hands <= 0 && g.chance(85) {
		g.work()
	}
	if ending {
		g.hands--
	}
	g.call(one(g, worker, worker, worker, worker, worker, worker, second, second, second, foreign, narrow), http.MethodPost, "/tasks/"+g.inHand()+"/"+what, body)
}

func (g *generator) heartbeat() {
	f := fields{}
	g.some(&f, 70, "extendSeconds", around(g.profile.leaseSeconds, "600", "3600", "0", beyond, "-1")...)
	if g.chance(20) {
		f = nil
	}
	g.report("heartbeat", false, f)
}

func (g *generator) progress() {
	f := fields{}
	g.some(&f, 96, "progress", `{"processed":250,"total":1000}`, "0.50", `"<half>"`, null, "false", "12345678901234567890", `{"b":1, "a":2}`, `"{{repeat:65534:p}}"`, beyond, `"{{repeat:65535:p}}"`)
	g.report("progress", false, f)
}

var reasons = []string{`"no disk"`, `"<b>&"`, `""`, `"{{repeat:1100:é}}"`, `"two\nlines"`, `" "`}

func (g *generator) nack() {
	f := fields{}
	g.some(&f, 30, "delaySeconds", "0", "600", "600", "900", "901", "3600", beyond, "-1")
	g.some(&f, 45, "backoff", yes, yes, yes, "false")
	g.some(&f, 15, "retryable", "false", "false", yes)
	g.some(&f, 40, "reason", reasons...)
	if g.chance(15) {
		f = nil
	}
	g.report("nack", true, f)
}

func (g *generator) deferTask() {
	f := fields{}
	g.some(&f, 30, "delaySeconds", "0", "600", "900", "901", beyond, "-1")
	g.some(&f, 40, "reason", reasons...)
	if g.chance(15) {
		f = nil
	}
	g.report("defer", true, f)
}

func (g *generator) abandon() { g.report("abandon", true, nil) }

func (g *generator) resultFields() fields {
	status := g.value("COMPLETED", "COMPLETED", "COMPLETED", "COMPLETED", "FAILED", "FAILED", "FAILED", "CANCELLED", beyond, "completed", "DONE", "")
	f := fields{{statusField, quoted(status)}}
	g.some(&f, 50, "result", `{"ok":true}`, `{"z":1,"a":{"n":12345678901234567890,"f":1.50}}`, `{}`, null, `{"html":"<b>&\u2028"}`, beyond, "1", `[1]`, `{"x":1e400}`)
	if status == "FAILED" {
		f = append(f, field{"error", g.value(append(reasons, beyond, `""`, null)...)})
	} else if g.wild {
		g.some(&f, 20, "error", reasons...)
	}
	g.some(&f, 12, "artifacts", `[{"name":"a.pdf","url":"https://files.test/a.pdf?x=1&y=<2>"}]`, `[{"name":"a","url":"x"},{"name":"b","url":"s3://b/k"}]`, "[]", beyond, `[{"url":"x"}]`, `[{"name":"a"}]`, `[{"name":"c","contentBase64":"AAAA"}]`)
	if g.wild {
		g.some(&f, 10, "workerId", `"somebody"`)
	}
	return f
}

func (g *generator) result() { g.report("result", true, g.resultFields()) }

func (g *generator) resultBatch() {
	count := min(one(g, 1, 2, 2, 3), g.profile.resultBatch)
	if g.wild && g.chance(20) {
		count = one(g, 0, g.profile.resultBatch) + g.rng.IntN(2)
	}
	items := make([]string, count)
	for i := range items {
		items[i] = append(fields{{taskIDField, quoted(g.inHand())}}, g.resultFields()...).String()
	}
	g.call(one(g, worker, worker, second, narrow), http.MethodPost, "/tasks/batch/results", fields{{"results", list(items)}})
}
