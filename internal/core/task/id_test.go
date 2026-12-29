package task

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// An ID begins with the time, so the order also holds between processes, as far as their
// clocks agree. Within one process it holds however fast the IDs are made.
func TestAnIDSortsBehindThoseBefore(t *testing.T) {
	last := ""
	for range 10_000 {
		began := time.Now().Truncate(time.Millisecond)
		id := NewID()
		sec, nsec := uuid.MustParse(id).Time().UnixTime()
		if at := time.Unix(sec, nsec); at.Before(began) || at.After(time.Now().Add(time.Second)) {
			t.Fatalf("%s says %s, and it is %s", id, at, began)
		}
		if id <= last || !domain.ValidTaskID(id) {
			t.Fatalf("%s comes after %s", id, last)
		}
		last = id
	}
}
