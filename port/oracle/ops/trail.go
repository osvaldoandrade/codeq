//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
)

var auditOps = []Op{
	{
		Name: "audit.close", In: "subject facts kept now answer", Out: "verdict staged record",
		From: "internal/core/audit.Open, the methods of Entry, Entry.Close; facts are [what, name, number, text, truth value], and the record is without its random ID",
		Do:   closeEntry,
	},
	{
		Name: "audit.selects", In: "query record", Out: "selects", From: "internal/core/audit.Query.Selects",
		Do: func(in Args) Answer { return ok(decoded[audit.Query](in, 0).Selects(decoded[audit.Record](in, 1))) },
	},
	{
		Name: "audit.actions", In: "", Out: "names", From: "internal/core/audit.Actions",
		Do: func(Args) Answer { return ok(encoded(audit.Actions())) },
	},
}

// fact is something that a use case tells about its action.
type fact struct {
	What   string `json:"what"`
	Name   string `json:"name,omitempty"`
	Number int64  `json:"number,omitempty"`
	After  int64  `json:"after,omitempty"`
	Text   string `json:"text,omitempty"`
	Truth  bool   `json:"truth,omitempty"`
}

func closeEntry(in Args) Answer {
	now := in.Time(3)
	entry := audit.Open(decoded[audit.Subject](in, 0), in.Bool(2), func() time.Time { return now })
	staged := false
	for _, f := range decoded[[]fact](in, 1) {
		tell(entry, f, &staged)
	}
	record, verdict := entry.Close(decoded[audit.Answer](in, 4))
	record.ID = ""
	return ok(int(verdict), staged, encoded(record))
}

func tell(entry *audit.Entry, f fact, staged *bool) {
	tells := map[string]func(){
		"target":      func() { entry.Target(f.Text) },
		"handed_on":   entry.HandedOn,
		"unchanged":   entry.Unchanged,
		"versions":    func() { entry.Versions(f.Number, f.After) },
		"count":       func() { entry.Count(f.Name, int(f.Number)) },
		"flag":        func() { entry.Flag(f.Name, f.Truth) },
		"text":        func() { entry.Text(f.Name, f.Text) },
		"applied":     entry.Applied,
		"interrupted": entry.Interrupted,
		"announce":    func() { _ = entry.Announce(func(audit.Record) error { return nil }) },
		"stage":       func() { entry.Stage(func(audit.Record) error { *staged = true; return nil }) },
	}
	told, known := tells[f.What]
	if !known {
		panic(badQuestion("no fact " + f.What))
	}
	told()
}
