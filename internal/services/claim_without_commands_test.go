package services

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// claimWarnings returns the tenant and the worker of every warning about a
// claim without commands in log, and fails on any other line.
func claimWarnings(t *testing.T, log string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		if line == "" {
			continue
		}
		var entry struct{ Level, Msg, Event, TenantID, WorkerID string }
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if entry.Level != "WARN" || entry.Event != "codeq_deprecated_claim" || !strings.Contains(entry.Msg, "only until v0.7.0; name the commands in the claim") {
			t.Fatalf("log line %q, want a warning that says what to do", line)
		}
		out = append(out, entry.TenantID+"/"+entry.WorkerID)
	}
	return out
}

// TestAClaimWithoutCommandsIsForTheBuiltInOnes: until v0.7.0 it is for the two
// commands codeQ began with, one task or several, and for no other.
func TestAClaimWithoutCommandsIsForTheBuiltInOnes(t *testing.T) {
	ctx, svc := setupSchedulerTest(t)
	create := func(cmd domain.Command) {
		t.Helper()
		if _, err := svc.CreateTask(ctx, cmd, `{}`, 5, "", 3, "", "", "", time.Time{}, 0, ""); err != nil {
			t.Fatalf("create %s: %v", cmd, err)
		}
	}
	builtIn := []domain.Command{domain.CmdGenerateCreative, domain.CmdGenerateMaster}
	for name, claim := range map[string]func(commands []domain.Command) []*domain.Task{
		"one by one": func(commands []domain.Command) []*domain.Task {
			var tasks []*domain.Task
			for {
				task, ok, err := svc.ClaimTask(ctx, "worker-1", commands, 60, 0, "")
				if err != nil {
					t.Fatalf("claim: %v", err)
				}
				if !ok {
					return tasks
				}
				tasks = append(tasks, task)
			}
		},
		"several at once": func(commands []domain.Command) []*domain.Task {
			tasks, err := svc.ClaimManyTasks(ctx, "worker-1", commands, 60, 5, "")
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			return tasks
		},
	} {
		for _, commands := range [][]domain.Command{nil, {}} {
			for _, cmd := range append([]domain.Command{"render"}, builtIn...) {
				create(cmd)
			}
			var got []domain.Command
			for _, task := range claim(commands) {
				got = append(got, task.Command)
			}
			slices.Sort(got)
			if !slices.Equal(got, builtIn) {
				t.Errorf("%s, commands %#v: got tasks of %q, want %q", name, commands, got, builtIn)
			}
			if named := claim([]domain.Command{"render"}); len(named) != 1 {
				t.Errorf("%s: %d tasks of the other command are left, want 1", name, len(named))
			}
		}
	}
}

// TestClaimsWithoutCommandsAreLoggedOnceAnHour: once for each tenant, however
// the claims are made and whatever they find.
func TestClaimsWithoutCommandsAreLoggedOnceAnHour(t *testing.T) {
	ctx, start := context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := start
	var log bytes.Buffer
	svc := NewSchedulerService(openPebbleStores(t).tasks, nil, nil, time.UTC, func() time.Time { return clock }, 60, 50, 3, "fixed", 1, 900,
		WithLogger(slog.New(slog.NewJSONHandler(&log, nil))))
	claim := func(worker, tenant string, commands ...domain.Command) {
		t.Helper()
		if _, _, err := svc.ClaimTask(ctx, worker, commands, 60, 0, tenant); err != nil {
			t.Fatalf("claim: %v", err)
		}
		if _, err := svc.ClaimManyTasks(ctx, worker, commands, 60, 2, tenant); err != nil {
			t.Fatalf("claim several: %v", err)
		}
	}
	expect := func(when string, want ...string) {
		t.Helper()
		if got := claimWarnings(t, log.String()); !slices.Equal(got, want) {
			t.Fatalf("%s: warned about %q, want %q", when, got, want)
		}
	}

	claim("worker-1", "acme", domain.CmdGenerateMaster)
	expect("a claim that names a command")
	if _, _, err := svc.ClaimTask(ctx, "", nil, 60, 0, "acme"); err == nil {
		t.Fatal("a claim of nobody was made")
	}
	expect("a claim that is refused")
	claim("worker-1", "acme")
	claim("worker-2", "acme")
	expect("the claims of one tenant", "acme/worker-1")
	claim("worker-1", "globex")
	expect("another tenant", "acme/worker-1", "globex/worker-1")
	clock = start.Add(time.Hour - time.Nanosecond)
	claim("worker-2", "acme")
	expect("before the hour is over", "acme/worker-1", "globex/worker-1")
	clock = start.Add(time.Hour)
	claim("worker-2", "acme")
	claim("worker-1", "acme")
	expect("an hour later", "acme/worker-1", "globex/worker-1", "acme/worker-2")
}

// TestClaimNoticeForgets: a tenant that stopped claiming without commands takes
// no memory, and a crowd of claims at one moment is worth one line.
func TestClaimNoticeForgets(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var notice claimNotice
	for i := range 100 {
		if !notice.due(string(rune('a'+i)), now) {
			t.Fatalf("the first claim of tenant %d is not due", i)
		}
	}
	now = now.Add(claimWithoutCommandsEvery)
	var passed atomic.Int32
	var claims sync.WaitGroup
	for range 32 {
		claims.Add(1)
		go func() {
			defer claims.Done()
			if notice.due("acme", now) {
				passed.Add(1)
			}
		}()
	}
	claims.Wait()
	if passed.Load() != 1 || len(notice.last) != 1 {
		t.Fatalf("%d claims of one tenant are due and %d tenants are remembered, want 1 and 1", passed.Load(), len(notice.last))
	}
}
