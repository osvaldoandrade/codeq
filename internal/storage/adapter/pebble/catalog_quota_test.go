package pebble

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// limits.maxTopicsPerTenant, limits.maxSchedulesPerTenant and
// limits.maxSubscriptionsPerTopic: a tenant at its quota stores nothing new in the
// catalog.

// boundedCatalog is what the catalogs have in common for a quota.
type boundedCatalog struct {
	put    func(tenant, name string, version int) error
	remove func(tenant, name string) error
}

// boundedCatalogs opens each catalog of a store at a quota, by the name of its
// setting.
var boundedCatalogs = map[string]func(db *DB, quota int64) boundedCatalog{
	"maxTopicsPerTenant": func(db *DB, quota int64) boundedCatalog {
		store := NewTopicStore(db)
		store.SetLimits(limits.Limits{MaxTopicsPerTenant: quota})
		return boundedCatalog{
			put: func(tenant, name string, version int) error {
				topic, err := queuetopic.New(tenant, name, testPolicy(version), testNow)
				if err == nil {
					_, _, _, err = store.Upsert(context.Background(), topic)
				}
				return err
			},
			remove: func(tenant, name string) error { return store.Delete(context.Background(), tenant, name) },
		}
	},
	"maxSchedulesPerTenant": func(db *DB, quota int64) boundedCatalog {
		store := NewScheduleStore(db)
		store.SetLimits(limits.Limits{MaxSchedulesPerTenant: quota})
		return boundedCatalog{
			put: func(tenant, name string, version int) error {
				spec := schedule.Spec{Cron: hourlyRule, Command: "SYNC", MaxAttempts: version}
				desired, err := schedule.New(tenant, name, spec, ruleParser, testNow)
				if err == nil {
					_, _, err = store.Upsert(context.Background(), desired)
				}
				return err
			},
			remove: func(tenant, name string) error { return store.Delete(context.Background(), tenant, name) },
		}
	},
	// The subscriptions of the topic "events", which every tenant has.
	"maxSubscriptionsPerTopic": func(db *DB, quota int64) boundedCatalog {
		store := NewTopicStore(db)
		store.SetLimits(limits.Limits{MaxSubscriptionsPerTopic: quota})
		return boundedCatalog{
			put: func(tenant, name string, version int) error {
				topic, err := queuetopic.New(tenant, "events", testPolicy(1), testNow)
				if err == nil {
					_, _, _, err = store.Upsert(context.Background(), topic)
				}
				if err != nil {
					return err
				}
				sub, err := queuetopic.NewSubscription(tenant, "events", name, testPolicy(version), nil, testNow)
				if err == nil {
					_, _, err = store.UpsertSubscription(context.Background(), sub)
				}
				return err
			},
			remove: func(tenant, name string) error {
				return store.DeleteSubscription(context.Background(), tenant, "events", name, vacant)
			},
		}
	},
}

func TestCatalogQuota(t *testing.T) {
	const tenant, neighbor = "acme", "acme-2" // the keys of the one start like those of the other
	for setting, open := range boundedCatalogs {
		t.Run(setting, func(t *testing.T) {
			dir := t.TempDir()
			db := openScheduleDB(t, dir)
			catalog := open(db, 2)
			stored := func(tenant, name string, version int) {
				t.Helper()
				if err := catalog.put(tenant, name, version); err != nil {
					t.Fatalf("%s of %s: %v", name, tenant, err)
				}
			}
			refused := func(tenant, name string) {
				t.Helper()
				label := map[string]string{"quota": setting}
				before := counterOf(t, "codeq_quota_refused_total", label)
				err := catalog.put(tenant, name, 1)
				if !errors.Is(err, domain.ErrQuotaExceeded) || !strings.Contains(err.Error(), "limits."+setting) {
					t.Fatalf("%s of %s: %v, want %s", name, tenant, err, domain.ErrQuotaExceeded.Code)
				}
				if got := counterOf(t, "codeq_quota_refused_total", label); got != before+1 {
					t.Fatalf("codeq_quota_refused_total went from %v to %v", before, got)
				}
			}

			stored(neighbor, "a", 1)
			stored(neighbor, "b", 1)
			stored(tenant, "a", 1)
			stored(tenant, "b", 1)
			refused(tenant, "c")
			refused(neighbor, "c")
			stored(tenant, "a", 1) // as it is
			stored(tenant, "a", 2) // changed
			if err := catalog.remove(tenant, "b"); err != nil {
				t.Fatal(err)
			}
			stored(tenant, "c", 1)
			refused(tenant, "b")

			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openScheduleDB(t, dir)
			t.Cleanup(func() { _ = db.Close() })
			catalog = open(db, 2)
			refused(tenant, "b")
			catalog = open(db, 1) // below what is there
			stored(tenant, "a", 3)
			stored(tenant, "c", 3)
			refused(tenant, "b")
			catalog = open(db, 0)
			stored(tenant, "b", 1)
		})
	}
}

func TestCatalogQuotaIsExactForConcurrentPuts(t *testing.T) {
	const quota, clients = 5, 20
	for setting, open := range boundedCatalogs {
		t.Run(setting, func(t *testing.T) {
			catalog := open(openTestDB(t), quota)
			var stored atomic.Int64
			var running sync.WaitGroup
			for i := range clients {
				running.Go(func() {
					switch err := catalog.put("acme", fmt.Sprintf("entry-%d", i), 1); {
					case err == nil:
						stored.Add(1)
					case !errors.Is(err, domain.ErrQuotaExceeded):
						t.Errorf("put %d: %v", i, err)
					}
				})
			}
			running.Wait()
			if got := stored.Load(); got != quota {
				t.Fatalf("%d of %d puts were stored, want %d", got, clients, quota)
			}
		})
	}
}

// TestCatalogThatCannotBeCounted: without the number there is no new entry, but
// what exists can be stored again.
func TestCatalogThatCannotBeCounted(t *testing.T) {
	db := newMemoryDB()
	db.iterErr = errors.New("the store cannot iterate")
	store := &TopicStore{db: db}
	first, second := mustTopic(t, "acme", 1, testNow), mustTopic(t, "acme", 2, testNow)
	if _, _, _, err := store.Upsert(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	store.SetLimits(limits.Limits{MaxTopicsPerTenant: 10})
	if _, _, changed, err := store.Upsert(context.Background(), second); err != nil || !changed {
		t.Fatalf("change: %v, %v", changed, err)
	}
	if _, _, _, err := store.Upsert(context.Background(), mustTopic(t, "other", 1, testNow)); err == nil || errors.Is(err, domain.ErrQuotaExceeded) {
		t.Fatalf("new topic: %v, want the error of the store", err)
	}
	if db.setCalls != 2 {
		t.Fatalf("%d writes, want 2", db.setCalls)
	}
}
