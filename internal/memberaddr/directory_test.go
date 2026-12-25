package memberaddr

import (
	"bytes"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

func TestRecordsComeBeforeTheSetting(t *testing.T) {
	var (
		records map[string]membership.Member
		failure error
		logs    bytes.Buffer
	)
	configured := map[string]string{"n1": "http://one", "n2": "http://two"}
	d := New(func() (map[string]membership.Member, error) { return records, failure }, configured, slog.New(slog.NewTextHandler(&logs, nil)))
	check := func(step string, want map[string]string) {
		t.Helper()
		if got := d.All(); !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", step, got, want)
		}
		for _, id := range []string{"n1", "n2", "n4"} {
			if got := d.Of(id); got != want[id] {
				t.Errorf("%s: %s is at %q, want %q", step, id, got, want[id])
			}
		}
	}

	check("without a record", configured)
	records = map[string]membership.Member{"n2": {ID: "n2", HTTPAddr: "http://moved"}, "n4": {ID: "n4", HTTPAddr: "http://four"}}
	check("a member moved and another was added", map[string]string{"n1": "http://one", "n2": "http://moved", "n4": "http://four"})
	delete(records, "n4")
	check("the added member was removed", map[string]string{"n1": "http://one", "n2": "http://moved"})

	failure = errors.New("disk on fire")
	check("records that cannot be read", configured)
	if n := strings.Count(logs.String(), "disk on fire"); n != 1 {
		t.Errorf("the log says %d times that the records cannot be read:\n%s", n, logs.String())
	}
	failure = nil
	check("records that can be read again", map[string]string{"n1": "http://one", "n2": "http://moved"})
	failure = errors.New("disk on fire")
	d.Of("n1")
	if n := strings.Count(logs.String(), "disk on fire"); n != 2 {
		t.Errorf("a second failure is logged %d times in all, want 2", n)
	}
	if maps.Equal(configured, d.All()) != true || len(configured) != 2 {
		t.Errorf("the setting was changed: %v", configured)
	}
}

func TestADirectoryThatKnowsNobody(t *testing.T) {
	d := New(func() (map[string]membership.Member, error) { return nil, nil }, nil, slog.Default())
	if got := d.All(); got == nil || len(got) != 0 {
		t.Errorf("addresses = %v", got)
	}
	if got := d.Of("n1"); got != "" {
		t.Errorf("n1 is at %q", got)
	}
}
