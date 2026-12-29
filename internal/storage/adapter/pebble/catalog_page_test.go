package pebble

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// listedCatalog is a catalog that is read page by page.
type listedCatalog struct {
	boundedCatalog
	// id is what the key of an entry has behind the prefix of the catalog.
	id func(tenant, name string) string
	// page returns the names on one page and the cursor of the next one.
	page func(tenant string, limit int, cursor string) (names []string, next string, err error)
}

// listedCatalogs opens each catalog of a store, by the name of its listing.
var listedCatalogs = map[string]func(db *DB) listedCatalog{
	"topics": func(db *DB) listedCatalog {
		store := NewTopicStore(db)
		return listedCatalog{
			boundedCatalog: boundedCatalogs["maxTopicsPerTenant"](db, 0),
			id:             queuetopic.PhysicalID,
			page: func(tenant string, limit int, cursor string) ([]string, string, error) {
				page, err := store.List(context.Background(), tenant, limit, cursor)
				return entryNames(page.Topics, func(topic queuetopic.Topic) string { return topic.TopicName }), page.NextCursor, err
			},
		}
	},
	"schedules": func(db *DB) listedCatalog {
		store := NewScheduleStore(db)
		return listedCatalog{
			boundedCatalog: boundedCatalogs["maxSchedulesPerTenant"](db, 0),
			id:             schedule.PhysicalID,
			page: func(tenant string, limit int, cursor string) ([]string, string, error) {
				page, err := store.ListPage(context.Background(), tenant, limit, cursor)
				return entryNames(page.Schedules, func(sc schedule.Schedule) string { return sc.Name }), page.NextCursor, err
			},
		}
	},
	// The subscriptions of the topic "events". A tenant without the topic has none.
	"topic-subscriptions": func(db *DB) listedCatalog {
		store := NewTopicStore(db)
		return listedCatalog{
			boundedCatalog: boundedCatalogs["maxSubscriptionsPerTopic"](db, 0),
			id:             func(tenant, name string) string { return tenant + ".events:" + name },
			page: func(tenant string, limit int, cursor string) ([]string, string, error) {
				page, err := store.Subscriptions(context.Background(), tenant, "events", limit, cursor)
				if errors.Is(err, domain.ErrNotFound) {
					err = nil
				}
				return entryNames(page.Subscriptions, func(sub queuetopic.Subscription) string { return sub.Name }), page.NextCursor, err
			},
		}
	},
}

func entryNames[E any](entries []E, name func(E) string) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, name(entry))
	}
	return names
}

func (c listedCatalog) mustPut(t *testing.T, tenant string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := c.put(tenant, name, 1); err != nil {
			t.Fatalf("put %s of %s: %v", name, tenant, err)
		}
	}
}

// listing returns the names on all pages of a tenant. before runs before every
// page but the first and gets the name on which the last one ended. A page that
// does not go on behind that name fails the listing, which might never end.
func (c listedCatalog) listing(tenant string, limit int, before func(last string)) ([]string, error) {
	all := []string{}
	last := ""
	for cursor := ""; ; {
		names, next, err := c.page(tenant, limit, cursor)
		if err != nil {
			return nil, err
		}
		if len(names) > 0 && names[0] <= last {
			return nil, fmt.Errorf("the page %v comes after one that ended on %s", names, last)
		}
		all = append(all, names...)
		if next == "" {
			return all, nil
		}
		if len(names) != limit {
			return nil, fmt.Errorf("a page with a cursor has %d entries, want %d", len(names), limit)
		}
		cursor, last = next, names[limit-1]
		before(last)
	}
}

func TestCatalogPagesFollowTheNames(t *testing.T) {
	const tenant = "acme"
	names := []string{"a", "a-1", "a0", "a0-b", "a1", "b", "z"} // in the order of their bytes
	for kind, open := range listedCatalogs {
		t.Run(kind, func(t *testing.T) {
			catalog := open(openTestDB(t))
			for i := range names {
				catalog.mustPut(t, tenant, names[(i*3)%len(names)])
			}
			// Their keys are next to the ones of the tenant, on both sides.
			for _, neighbor := range []string{"acm", "acme-eu", "acme2", "acmf"} {
				catalog.mustPut(t, neighbor, "a", neighbor)
			}
			for limit := 1; limit <= len(names)+1; limit++ {
				pages := 1
				got, err := catalog.listing(tenant, limit, func(string) { pages++ })
				if err != nil || !slices.Equal(got, names) {
					t.Fatalf("pages of %d: %v, %v; want %v", limit, got, err, names)
				}
				// Also when the last page is full, nothing follows it.
				if want := (len(names) + limit - 1) / limit; pages != want {
					t.Errorf("%d pages of %d, want %d", pages, limit, want)
				}
			}
			if got, next, err := catalog.page("nobody", 1, ""); err != nil || len(got) != 0 || next != "" {
				t.Errorf("a tenant without entries: %v, %q, %v", got, next, err)
			}
		})
	}
}

// changing is a tenant whose catalog changes while it is listed: the kept entries
// stay all the time, and the others, whose names are between theirs, come and go.
type changing struct {
	catalog      listedCatalog
	tenant       string
	kept, others []string
}

func newChanging(t *testing.T, catalog listedCatalog) changing {
	t.Helper()
	c := changing{catalog: catalog, tenant: "acme"}
	for i := range 40 {
		name := fmt.Sprintf("entry-%02d", i)
		if i%2 == 0 {
			c.kept = append(c.kept, name)
		} else {
			c.others = append(c.others, name)
		}
	}
	catalog.mustPut(t, c.tenant, c.kept...)
	return c
}

// check returns what is wrong with a listing: it has to name every kept entry
// once and no entry twice, in their order.
func (c changing) check(listed []string) error {
	kept := 0
	for i, name := range listed {
		if i > 0 && name <= listed[i-1] {
			return fmt.Errorf("%s comes after %s in %v", name, listed[i-1], listed)
		}
		if _, found := slices.BinarySearch(c.kept, name); found {
			kept++
		}
	}
	if kept != len(c.kept) {
		return fmt.Errorf("%d of the %d entries that never went are in %v", kept, len(c.kept), listed)
	}
	return nil
}

// TestCatalogPagesWhileEntriesComeAndGo changes the catalog between any two pages.
// The entry behind which the next page starts is deleted each time, if it is not a
// kept one, and may be there again when the page is read.
func TestCatalogPagesWhileEntriesComeAndGo(t *testing.T) {
	for kind, open := range listedCatalogs {
		t.Run(kind, func(t *testing.T) {
			c := newChanging(t, open(openTestDB(t)))
			random := rand.New(rand.NewPCG(887, 1))
			for range 60 {
				limit := 1 + random.IntN(5)
				listed, err := c.catalog.listing(c.tenant, limit, func(last string) {
					if slices.Contains(c.others, last) {
						if err := c.catalog.remove(c.tenant, last); err != nil {
							t.Fatal(err)
						}
					}
					for range 3 {
						name := c.others[random.IntN(len(c.others))]
						if random.IntN(2) == 0 {
							c.catalog.mustPut(t, c.tenant, name)
						} else if err := c.catalog.remove(c.tenant, name); err != nil {
							t.Fatal(err)
						}
					}
				})
				if err == nil {
					err = c.check(listed)
				}
				if err != nil {
					t.Fatalf("pages of %d: %v", limit, err)
				}
			}
		})
	}
}

// TestCatalogPagesWithWriters is the same with writers that do not wait for the
// reader.
func TestCatalogPagesWithWriters(t *testing.T) {
	const writers = 2
	for kind, open := range listedCatalogs {
		t.Run(kind, func(t *testing.T) {
			c := newChanging(t, open(openTestDB(t)))
			done := make(chan struct{})
			var running sync.WaitGroup
			for w := range writers {
				running.Go(func() {
					for {
						for i := w; i < len(c.others); i += writers {
							select {
							case <-done:
								return
							default:
							}
							err := c.catalog.put(c.tenant, c.others[i], 1)
							if i > w && err == nil { // so that some are there and some are not
								err = c.catalog.remove(c.tenant, c.others[i-writers])
							}
							if err != nil {
								t.Errorf("writer %d: %v", w, err)
								return
							}
						}
					}
				})
			}
			defer running.Wait()
			defer close(done)

			seen := map[string]bool{}
			listings := 0
			wait.Until(t, 30*time.Second, "30 listings, and in one of them an entry of the writers", func() bool {
				listed, err := c.catalog.listing(c.tenant, 1+listings%5, func(string) {})
				if err == nil {
					err = c.check(listed)
				}
				if err != nil {
					t.Fatalf("listing %d: %v", listings, err)
				}
				for _, name := range listed {
					seen[name] = true
				}
				listings++
				return listings >= 30 && len(seen) > len(c.kept)
			})
		})
	}
}

func TestCatalogPageRefusesTheCursorOfAnotherListing(t *testing.T) {
	const tenant = "acme"
	db := openTestDB(t)
	cursors := map[string]map[string]string{} // by catalog and tenant
	for kind, open := range listedCatalogs {
		cursors[kind] = map[string]string{}
		for _, owner := range []string{tenant, "acme-eu"} {
			catalog := open(db)
			catalog.mustPut(t, owner, "a", "b")
			_, next, err := catalog.page(owner, 1, "")
			if err != nil || next == "" {
				t.Fatalf("first page of the %s of %s: cursor %q, %v", kind, owner, next, err)
			}
			cursors[kind][owner] = next
		}
	}
	encoded := base64.RawURLEncoding.EncodeToString
	for kind, open := range listedCatalogs {
		catalog := open(db)
		if names, _, err := catalog.page(tenant, 1, cursors[kind][tenant]); err != nil || !slices.Equal(names, []string{"b"}) {
			t.Fatalf("%s: the cursor of the listing itself: %v, %v", kind, names, err)
		}
		refused := map[string]string{
			"another tenant": cursors[kind]["acme-eu"],
			"not base64":     "!",
			"padded base64":  base64.URLEncoding.EncodeToString([]byte("codeq")),
			"another key":    encoded([]byte("codeq/tasks/1")),
			"no entry":       encoded([]byte("codeq/admin/" + kind + "/" + tenant)),
		}
		for other := range cursors {
			if other != kind {
				refused["the "+other] = cursors[other][tenant]
			}
		}
		for name, cursor := range refused {
			if names, next, err := catalog.page(tenant, 1, cursor); !errors.Is(err, domain.ErrInvalidCursor) || len(names) != 0 || next != "" {
				t.Errorf("%s: a cursor of %s: %v, %q, %v; want %v", kind, name, names, next, err, domain.ErrInvalidCursor)
			}
		}
	}
}

// An empty page is a list in JSON as well.
func TestCatalogPageWithoutEntries(t *testing.T) {
	db := openTestDB(t)
	topics, err := NewTopicStore(db).List(t.Context(), "acme", 1, "")
	if got, _ := json.Marshal(topics); err != nil || string(got) != `{"topics":[]}` {
		t.Errorf("no topics: %s, %v", got, err)
	}
	schedules, err := NewScheduleStore(db).ListPage(t.Context(), "acme", 1, "")
	if got, _ := json.Marshal(schedules); err != nil || string(got) != `{"schedules":[]}` {
		t.Errorf("no schedules: %s, %v", got, err)
	}
	storeTopic(t, NewTopicStore(db), mustTopic(t, "acme", 1, testNow))
	subs, err := NewTopicStore(db).Subscriptions(t.Context(), "acme", "events", 1, "")
	if got, _ := json.Marshal(subs); err != nil || string(got) != `{"subscriptions":[]}` {
		t.Errorf("no subscriptions: %s, %v", got, err)
	}
}

// A record that cannot be read fails the page and names the record. Without it the
// page would look complete.
func TestCatalogPageFailsWithTheRecordItCannotRead(t *testing.T) {
	for kind, open := range listedCatalogs {
		for problem, record := range map[string]string{"decode": "{", "identity does not match": "{}"} {
			db := openTestDB(t)
			catalog := open(db)
			catalog.mustPut(t, "acme", "a", "c")
			id := catalog.id("acme", "b")
			if err := db.Set([]byte("codeq/admin/"+kind+"/"+id), []byte(record)); err != nil {
				t.Fatal(err)
			}
			names, next, err := catalog.page("acme", 2, "")
			if err == nil || !strings.Contains(err.Error(), strconv.Quote(id)) || !strings.Contains(err.Error(), problem) || len(names) != 0 || next != "" {
				t.Errorf("%s with the record %s: %v, %q, %v", kind, record, names, next, err)
			}
		}
	}
}

func TestCatalogPageThatCannotBeRead(t *testing.T) {
	left, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewTopicStore(openTestDB(t)).List(left, "acme", 1, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("a client that left: %v", err)
	}
	unreadable := newMemoryDB()
	unreadable.iterErr = errors.New("read fault")
	if page, err := (&ScheduleStore{db: unreadable}).ListPage(t.Context(), "acme", 1, ""); err == nil || page.Schedules != nil {
		t.Errorf("a store that cannot be read: %+v, %v", page, err)
	}
}
