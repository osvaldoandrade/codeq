package pebble

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// listedQueues reads the pages of a listing to the last one. Every page but the last
// has as many queues as the query allows.
func listedQueues(t *testing.T, repo repository.TaskRepository, query domain.QueueQuery) []domain.QueueStats {
	t.Helper()
	var all []domain.QueueStats
	for {
		page, err := repo.ListQueues(t.Context(), query)
		if err != nil {
			t.Fatalf("the queues of %+v: %v", query, err)
		}
		if len(page.Queues) > query.Limit || page.NextCursor != "" && len(page.Queues) < query.Limit {
			t.Fatalf("a page of %d queues with the cursor %q, asked for %d", len(page.Queues), page.NextCursor, query.Limit)
		}
		all = append(all, page.Queues...)
		if page.NextCursor == "" {
			return all
		}
		query.Cursor = page.NextCursor
	}
}

// TestListQueues: the list has every queue with a task or a pause once, in the order of
// the tenants and the commands, with what QueueStats says about it.
func TestListQueues(t *testing.T) {
	type queue struct {
		tenant string
		cmd    domain.Command
	}
	for _, shards := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			ctx := t.Context()
			repo, states := storeWithPauses(t, shards)
			for _, query := range []domain.QueueQuery{{TenantID: scopeTenantA, Limit: 1}, {AllTenants: true, Limit: 1}} {
				if page, err := repo.ListQueues(ctx, query); err != nil || page.Queues == nil || len(page.Queues) != 0 || page.NextCursor != "" {
					t.Fatalf("an empty store has %+v, %v", page, err)
				}
			}
			seedTenantQueues(t, repo)
			for _, q := range []queue{{"", "legacy"}, {scopeTenantA, "finished"}} {
				task, err := repo.Enqueue(ctx, q.cmd, `{}`, 0, "", 1, "", "", "", time.Time{}, q.tenant)
				if err != nil {
					t.Fatal(err)
				}
				if q.cmd != "finished" {
					continue
				}
				if _, err := repo.CancelTask(ctx, coretask.Cancel{TaskID: task.ID, TenantID: q.tenant, Command: q.cmd}); err != nil {
					t.Fatal(err)
				}
			}
			mustPause(t, states, "Render", scopeTenantA)
			mustPause(t, states, "idle", scopeTenantA)
			mustPause(t, states, "old/name", scopeTenantB)

			want := []queue{
				{"", "legacy"},
				{scopeTenantA, "encode"},
				{scopeTenantA, "export"},
				{scopeTenantA, "idle"},
				{scopeTenantA, "render"},
				{scopeTenantB, "billing"},
				{scopeTenantB, "old/name"},
				{scopeTenantB, "render"},
			}
			check := func(query domain.QueueQuery, want []queue) {
				t.Helper()
				for _, query.Limit = range []int{1, 2, 3, len(want), 500} {
					var expected []domain.QueueStats
					for _, q := range want {
						stats, err := repo.QueueStats(ctx, q.cmd, q.tenant)
						if err != nil {
							t.Fatal(err)
						}
						if query.AllTenants {
							stats.TenantID = q.tenant
						}
						expected = append(expected, *stats)
					}
					if got := listedQueues(t, repo, query); !reflect.DeepEqual(got, expected) {
						t.Errorf("%+v lists\n%+v, want\n%+v", query, got, expected)
					}
				}
			}
			check(domain.QueueQuery{AllTenants: true}, want)
			for _, tenant := range []string{"", scopeTenantA, scopeTenantB} {
				check(domain.QueueQuery{TenantID: tenant}, slices.DeleteFunc(slices.Clone(want), func(q queue) bool { return q.tenant != tenant }))
			}
			if got := listedQueues(t, repo, domain.QueueQuery{TenantID: "tenant-c", Limit: 5}); len(got) != 0 {
				t.Errorf("a tenant without queues has %+v", got)
			}

			render, err := repo.QueueStats(ctx, "render", scopeTenantA)
			byPriority := []domain.PriorityCount{{Priority: 7, Count: 1}, {Priority: 0, Count: 2}}
			if err != nil || render.Ready != 3 || !reflect.DeepEqual(render.ReadyByPriority, byPriority) || render.Delayed != 1 || !render.Paused || render.PausedBy != "ops" {
				t.Errorf("the counters are %+v, %v", render, err)
			}
		})
	}
}

// TestListQueuesGoesOnWhereThePageEnded: queues that come up or run empty between two
// pages move none of the others.
func TestListQueuesGoesOnWhereThePageEnded(t *testing.T) {
	for name, repo := range layouts(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			ids := map[domain.Command]string{}
			add := func(commands ...domain.Command) {
				t.Helper()
				for _, cmd := range commands {
					task, err := repo.Enqueue(ctx, cmd, `{}`, 0, "", 1, "", "", "", time.Time{}, scopeTenantA)
					if err != nil {
						t.Fatal(err)
					}
					ids[cmd] = task.ID
				}
			}
			next := func(cursor string, want ...domain.Command) string {
				t.Helper()
				page, err := repo.ListQueues(ctx, domain.QueueQuery{TenantID: scopeTenantA, Limit: 2, Cursor: cursor})
				if err != nil {
					t.Fatal(err)
				}
				var got []domain.Command
				for _, q := range page.Queues {
					got = append(got, q.Command)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("the page has %q, want %q", got, want)
				}
				return page.NextCursor
			}
			add("b", "d", "f", "h", "j")
			cursor := next("", "b", "d")
			// The queue at the end of the page runs empty, one comes up before it and
			// one after it, and one that is still to come goes.
			for _, cmd := range []domain.Command{"d", "f"} {
				if err := repo.DeleteTask(ctx, ids[cmd]); err != nil {
					t.Fatal(err)
				}
			}
			add("a", "e")
			cursor = next(cursor, "e", "h")
			if cursor = next(cursor, "j"); cursor != "" {
				t.Errorf("the last page has the cursor %q", cursor)
			}
		})
	}
}

// TestListQueuesTakesOnlyItsOwnCursors: a cursor of another tenant is refused like one
// that somebody made up.
func TestListQueuesTakesOnlyItsOwnCursors(t *testing.T) {
	ctx := t.Context()
	for name, repo := range layouts(t) {
		seedTenantQueues(t, repo)
		first, err := repo.ListQueues(ctx, domain.QueueQuery{TenantID: scopeTenantA, Limit: 1})
		if err != nil || first.NextCursor == "" {
			t.Fatalf("%s: the first page is %+v, %v", name, first, err)
		}
		encode := func(name string) string { return base64.RawURLEncoding.EncodeToString([]byte(name)) }
		for _, cursor := range []string{first.NextCursor, "%", "!!!!", encode("render"), encode("/render"), "AA"} {
			for _, query := range []domain.QueueQuery{{TenantID: scopeTenantB}, {}, {TenantID: scopeTenantA}, {AllTenants: true}} {
				if cursor == first.NextCursor && (query.AllTenants || query.TenantID == scopeTenantA) {
					continue
				}
				query.Limit, query.Cursor = 5, cursor
				if page, err := repo.ListQueues(ctx, query); !errors.Is(err, domain.ErrInvalidCursor) || page != nil {
					t.Errorf("%s: %+v is answered with %+v, %v; want ErrInvalidCursor", name, query, page, err)
				}
			}
		}
	}
}

// TestListQueuesStopsWithTheRequest: the walk ends when the caller has left, and gives
// no partial list.
func TestListQueuesStopsWithTheRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, repo := range layouts(t) {
		seedTenantQueues(t, repo)
		for _, query := range []domain.QueueQuery{{TenantID: scopeTenantA, Limit: 5}, {AllTenants: true, Limit: 5}} {
			if page, err := repo.ListQueues(ctx, query); !errors.Is(err, context.Canceled) || page != nil {
				t.Errorf("%s: %+v is answered with %+v, %v; want context.Canceled", name, query, page, err)
			}
		}
	}
}
