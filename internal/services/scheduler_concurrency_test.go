package services

import (
	"errors"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A create carries its concurrency key and the limit to the store, unless they are
// not valid or the cluster does not know them yet. A wrong field is reported first,
// because waiting for the cluster would not help.
func TestCreateTaskWithAConcurrencyKey(t *testing.T) {
	pending := errors.New("the cluster is at version 1")
	var gate error
	asked := 0
	ctx, svc := setupSchedulerTest(t, WithConcurrencyKeys(func() error { asked++; return gate }))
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
		for _, gate = range []error{nil, pending} {
			asked = 0
			want := tc.want
			if want == nil && tc.key != "" {
				want = gate
			}
			task, err := create(tc.key, tc.limit)
			if !errors.Is(err, want) || (task != nil) != (want == nil) {
				t.Fatalf("%s, cluster %v: %+v, %v; want %v", name, gate, task, err, want)
			}
			if task != nil && (task.ConcurrencyKey != tc.key || task.ConcurrencyLimit != tc.limit) {
				t.Fatalf("%s: the task has the key %q and the limit %d", name, task.ConcurrencyKey, task.ConcurrencyLimit)
			}
			if tc.key == "" && asked != 0 {
				t.Fatalf("%s: a create without a key asked for the feature", name)
			}
		}
	}
}

// Without the option, as in the scheduler that creates the tasks of schedules, a
// key needs nothing.
func TestConcurrencyKeysWithoutAGate(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	task, err := svc.CreateTask(coretask.WithConcurrency(ctx, "customer-1", 0), "GENERATE_MASTER", `{}`, 0, "", 3, "", "", "", time.Time{}, 0, "tenant")
	if err != nil || task.ConcurrencyKey != "customer-1" {
		t.Fatalf("%+v, %v", task, err)
	}
}
