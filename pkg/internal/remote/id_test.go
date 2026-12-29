package remote

import (
	"testing"

	"github.com/google/uuid"
)

func TestAnIDBeginsWithTheTime(t *testing.T) {
	id, next := NewID(), NewID()
	if parsed, err := uuid.Parse(id); err != nil || parsed.Version() != 7 || next <= id {
		t.Errorf("the IDs of two tasks are %q and %q", id, next)
	}
}
