package pebble

import (
	"context"
	"encoding/base64"
	"slices"
)

// catalogPage returns up to limit entries of a catalog, in the order of their
// names, and the cursor of the next page if there is one. The keys of a catalog are
// its prefix and the id of an entry, and a listing has the entries whose ids are
// owner and a name: tenantIDs for the entries of a tenant, or subscriptionID without
// a name for the subscriptions of a topic.
//
// A page starts behind the name on which the page before it ended, whether or not
// that entry still exists. So an entry that is there all the time is on exactly
// one page, whatever is created and deleted between two pages, and also when
// another node of the cluster answers the next one.
//
// The cursor is the last key of a page. One that is no key of this owner in this
// catalog fails with domain.ErrInvalidCursor.
func catalogPage[E any](ctx context.Context, db database, catalog, owner string, limit int, cursor string, decode func(id string, record []byte) (E, error)) ([]E, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	prefix := []byte(catalog + owner)
	keys := keyRange{prefix, prefixUpper(prefix)}
	_, after, err := resumePoint([]keyRange{keys}, cursor)
	if err != nil {
		return nil, "", err
	}
	if after != nil {
		keys.lower = slices.Concat(after, []byte{0}) // the smallest key behind it
	}
	it, err := db.Iter(keys.lower, keys.upper)
	if err != nil {
		return nil, "", err
	}
	defer it.Close()

	entries := []E{}
	var last []byte
	for valid := it.First(); valid; valid = it.Next() {
		if len(entries) == limit {
			return entries, base64.RawURLEncoding.EncodeToString(last), nil
		}
		entry, err := decode(string(it.Key()[len(catalog):]), it.Value())
		if err != nil {
			return nil, "", err
		}
		entries = append(entries, entry)
		last = append(last[:0], it.Key()...)
	}
	if err := it.Error(); err != nil {
		return nil, "", err
	}
	return entries, "", nil
}

// tenantIDs starts the ids of what a tenant has in a catalog. No tenant has a '.' in
// it, so the ids of no other tenant begin so, whatever the names are.
func tenantIDs(tenantID string) string { return tenantID + "." }
