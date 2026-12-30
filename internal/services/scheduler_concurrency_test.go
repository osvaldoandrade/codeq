package services

import (
	"errors"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A create carries its concurrency key and the limit to the store, unless they are
// not valid.
func TestCreateTaskWithAConcurrencyKey(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	create := func(key string, limit int) (*domain.Task, error) {
		return svc.CreateTask(coretask.WithConcurrency(ctx, key, limit), "GENERATE_MASTER", `{}`, 0, "", 3, "", "", "", time.Time{}, 0, "tenant")
	}
	for name, tc := range map[string]struct {
		key   string
		limit int
		want  error
	}{
		"no key":              {"", 0, nil},
		"key":                 {"customer-1", 0, nil},
		"key and limit":       {"customer-1", 7, nil},
		"limit without a key": {"", 7, domain.ErrConcurrencyLimitWithoutKey},
		"key with a slash":    {"customer/1", 0, domain.ErrInvalidConcurrencyKey},
		"limit too high":      {"customer-1", domain.MaxConcurrencyLimit + 1, domain.ErrInvalidConcurrencyLimit},
	} {
		task, err := create(tc.key, tc.limit)
		if !errors.Is(err, tc.want) || (task != nil) != (tc.want == nil) {
			t.Fatalf("%s: %+v, %v; want %v", name, task, err, tc.want)
		}
		if task != nil && (task.ConcurrencyKey != tc.key || task.ConcurrencyLimit != tc.limit) {
			t.Fatalf("%s: the task has the key %q and the limit %d", name, task.ConcurrencyKey, task.ConcurrencyLimit)
		}
	}
}
