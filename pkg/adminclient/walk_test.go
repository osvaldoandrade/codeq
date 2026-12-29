package adminclient

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// iterators are the methods that walk over a list. items is the name of the list in the
// answer, and id the field of an item that says which one it is.
var iterators = map[string]struct {
	path, items, id string
	walk            func(ctx context.Context, c *Client, cursor string) iter.Seq2[string, error]
}{
	"Topics": {"/v1/codeq/admin/topics", "topics", "topicName", func(ctx context.Context, c *Client, cursor string) iter.Seq2[string, error] {
		return ids(c.Topics(ctx, TopicQuery{Limit: 2, Cursor: cursor}), func(t *Topic) string { return t.Name })
	}},
	"Subscriptions": {"/v1/codeq/admin/topics/orders/subscriptions", "subscriptions", "name", func(ctx context.Context, c *Client, cursor string) iter.Seq2[string, error] {
		return ids(c.Subscriptions(ctx, "orders", SubscriptionQuery{Limit: 2, Cursor: cursor}), func(s *Subscription) string { return s.Name })
	}},
	"Schedules": {"/v1/codeq/admin/schedules", "schedules", "name", func(ctx context.Context, c *Client, cursor string) iter.Seq2[string, error] {
		return ids(c.Schedules(ctx, ScheduleQuery{Limit: 2, Cursor: cursor}), func(s *Schedule) string { return s.Name })
	}},
	"Queues": {"/v1/codeq/admin/queues", "queues", "command", func(ctx context.Context, c *Client, cursor string) iter.Seq2[string, error] {
		return ids(c.Queues(ctx, QueueQuery{Limit: 2, Cursor: cursor}), func(q *domain.QueueStats) string { return string(q.Command) })
	}},
	"Tasks": {"/v1/codeq/admin/queues/MAIL/tasks", "tasks", "id", func(ctx context.Context, c *Client, cursor string) iter.Seq2[string, error] {
		return ids(c.Tasks(ctx, "MAIL", TaskQuery{State: domain.QueueStateDLQ, Limit: 2, Cursor: cursor}), func(t *domain.Task) string { return t.ID })
	}},
	"Callbacks": {"/v1/codeq/admin/callbacks", "callbacks", "id", func(ctx context.Context, c *Client, cursor string) iter.Seq2[string, error] {
		return ids(c.Callbacks(ctx, CallbackQuery{State: "failed", Limit: 2, Cursor: cursor}), func(cb *Callback) string { return cb.ID })
	}},
	"Audit": {"/v1/codeq/admin/audit", "records", "id", func(ctx context.Context, c *Client, cursor string) iter.Seq2[string, error] {
		return ids(c.Audit(ctx, AuditQuery{Limit: 2, Cursor: cursor}), func(r *AuditRecord) string { return r.ID })
	}},
}

// ids walks over the items of a list by what tells them apart.
func ids[T any](items iter.Seq2[*T, error], id func(*T) string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		for item, err := range items {
			if err != nil {
				yield("", err)
				continue
			}
			if !yield(id(item), nil) {
				return
			}
		}
	}
}

func TestIterators(t *testing.T) {
	for name, list := range iterators {
		t.Run(name, func(t *testing.T) {
			page := func(next string, items ...string) reply {
				for i, id := range items {
					items[i] = fmt.Sprintf(`{%q:%q}`, list.id, id)
				}
				return reply{status: http.StatusOK, body: fmt.Sprintf(`{%q:[%s],"nextCursor":%q}`, list.items, strings.Join(items, ","), next)}
			}
			// The second page is empty, and another one follows it.
			pages := []reply{page("2", "a", "b"), page("3"), page("", "c")}
			refused := refusal(http.StatusForbidden, "forbidden")

			for what, tc := range map[string]struct {
				replies []reply
				enough  int
				items   []string
				err     error
				cursors []string
			}{
				"to the end":     {replies: pages, items: []string{"a", "b", "c"}, cursors: []string{"1", "2", "3"}},
				"to an error":    {replies: []reply{pages[0], refused}, items: []string{"a", "b", ""}, err: domain.ErrForbidden, cursors: []string{"1", "2"}},
				"until it stops": {replies: pages, enough: 1, items: []string{"a"}, cursors: []string{"1"}},
			} {
				server := &nodes{replies: tc.replies}
				synctest.Test(t, func(t *testing.T) {
					c := server.client(t, oneNode)
					var items []string
					var last error
					for item, err := range list.walk(t.Context(), c, "1") {
						items, last = append(items, item), err
						if len(items) == tc.enough {
							break
						}
					}
					if !slices.Equal(items, tc.items) || !errors.Is(last, tc.err) {
						t.Errorf("%s: got %q, %v, want %q, %v", what, items, last, tc.items, tc.err)
					}
				})
				if cursors := cursorsOf(t, server, list.path); !slices.Equal(cursors, tc.cursors) {
					t.Errorf("%s: asked for the pages %q, want %q", what, cursors, tc.cursors)
				}
			}

			// Whoever walks twice begins twice.
			server := &nodes{replies: slices.Concat(pages, pages)}
			synctest.Test(t, func(t *testing.T) {
				c := server.client(t, oneNode)
				walk := list.walk(t.Context(), c, "1")
				for range 2 {
					for _, err := range walk {
						if err != nil {
							t.Error(err)
						}
					}
				}
			})
			if cursors := cursorsOf(t, server, list.path); !slices.Equal(cursors, []string{"1", "2", "3", "1", "2", "3"}) {
				t.Errorf("two walks asked for the pages %q", cursors)
			}
		})
	}
}

// cursorsOf returns the cursors that the nodes were asked for, and fails the test for a
// request that is not for this list or not for two items.
func cursorsOf(t *testing.T, server *nodes, path string) []string {
	t.Helper()
	var cursors []string
	for _, request := range server.requests() {
		asked, err := url.Parse(strings.TrimPrefix(request, "GET "))
		if err != nil {
			t.Fatal(err)
		}
		if asked.Path != path || asked.Query().Get("limit") != "2" {
			t.Errorf("sent %s", request)
		}
		cursors = append(cursors, asked.Query().Get("cursor"))
	}
	return cursors
}
