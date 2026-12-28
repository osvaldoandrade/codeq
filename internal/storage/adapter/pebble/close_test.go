package pebble

import (
	"errors"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// A write that comes while the store closes can get into the queue after the last one
// was taken out of it. It gets an error like any other write on a closed store.
func TestAWriteOnAClosedStoreIsRefused(t *testing.T) {
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// It gets into the queue by chance, so one try proves nothing.
	const tries = 30
	outcomes := make(chan error, tries)
	for range tries {
		go func() { outcomes <- db.write(nil) }()
	}
	timeout := time.After(wait.DefaultTimeout)
	for i := range tries {
		select {
		case err := <-outcomes:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("a write on a closed store: %v, want ErrClosed", err)
			}
		case <-timeout:
			t.Fatalf("%d of %d writes got no answer", tries-i, tries)
		}
	}
}
