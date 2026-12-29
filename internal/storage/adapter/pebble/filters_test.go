package pebble

import "testing"

// TestALookupAsksTheFilters: a key that is not in a table costs no read of a block (#957).
func TestALookupAsksTheFilters(t *testing.T) {
	db := openTestDB(t)
	for _, key := range []string{"key-1", "key-3"} {
		if err := db.Set([]byte(key), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Raw().Flush(); err != nil {
		t.Fatal(err)
	}
	before := db.Raw().Metrics().Filter.Hits
	if there, err := db.Has([]byte("key-2")); there || err != nil {
		t.Fatalf("a key that is not there: %v, %v", there, err)
	}
	if after := db.Raw().Metrics().Filter.Hits; after == before {
		t.Error("no filter answered for a key that is not there")
	}
}
