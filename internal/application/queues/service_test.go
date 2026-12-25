package queues

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	testCmd    = domain.Command("render")
	testTenant = "tenant-a"
	testUser   = "alice"
)

var (
	testNow   = time.Date(2026, 12, 25, 10, 0, 0, 0, time.FixedZone("UTC-3", -3*60*60))
	errBroken = errors.New("disk")
)

// fakeStore answers for the queue states and for the tasks, and writes down
// what it is asked for, in order.
type fakeStore struct {
	paused  *domain.QueuePause
	ready   int
	purge   domain.QueuePurge
	failing string // the name of the call that fails
	calls   []string

	purgeState domain.QueueState
	purgeLimit int
	listCtx    context.Context
}

func (f *fakeStore) did(call string) error {
	f.calls = append(f.calls, call)
	if call == f.failing {
		return errBroken
	}
	return nil
}

func (f *fakeStore) Pause(_ context.Context, _ domain.Command, _ string, pause domain.QueuePause) (domain.QueuePause, bool, error) {
	if err := f.did("pause"); err != nil {
		return domain.QueuePause{}, false, err
	}
	if f.paused != nil {
		return *f.paused, false, nil
	}
	pause.Paused = true
	f.paused = &pause
	return pause, true, nil
}

func (f *fakeStore) Resume(context.Context, domain.Command, string) (domain.QueuePause, error) {
	if err := f.did("resume"); err != nil || f.paused == nil {
		return domain.QueuePause{}, err
	}
	ended := *f.paused
	f.paused = nil
	return ended, nil
}

func (f *fakeStore) AwaitClaims(context.Context) error { return f.did("await claims") }

func (f *fakeStore) ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, _ string) (*domain.TaskPage, error) {
	f.listCtx = ctx
	if err := f.did("list"); err != nil {
		return nil, err
	}
	page := &domain.TaskPage{}
	if cmd == testCmd && tenantID == testTenant && state == domain.QueueStateReady && len(metadata) == 0 {
		for range min(f.ready, limit) {
			page.Tasks = append(page.Tasks, &domain.Task{})
		}
	}
	return page, nil
}

func (f *fakeStore) PurgeQueue(_ context.Context, _ domain.Command, _ string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	f.purgeState, f.purgeLimit = state, limit
	if err := f.did("purge"); err != nil {
		return nil, err
	}
	out := f.purge
	return &out, nil
}

func (f *fakeStore) NotifyQueueReady(ctx context.Context, cmd domain.Command, tenantID string) {
	if cmd == testCmd && tenantID == testTenant && ctx.Err() == nil {
		_ = f.did("notify")
	}
}

func (f *fakeStore) requireCalls(t *testing.T, what string, want ...string) {
	t.Helper()
	if got := strings.Join(f.calls, ", "); got != strings.Join(want, ", ") {
		t.Fatalf("%s: called %q, want %q", what, got, strings.Join(want, ", "))
	}
	f.calls = nil
}

type fixture struct {
	*Service
	store       *fakeStore
	unavailable error // what the cluster has against the feature
	log         bytes.Buffer
}

func newFixture() *fixture {
	f := &fixture{store: &fakeStore{}}
	f.Service = NewService(f.store, f.store, f.store, func() error { return f.unavailable }, slog.New(slog.NewTextHandler(&f.log, nil)), func() time.Time { return testNow })
	return f
}

// logged returns what was logged since the last call, one event per line.
func (f *fixture) logged() string {
	defer f.log.Reset()
	return f.log.String()
}

func TestPauseReturnsOnceNoClaimCanTakeATask(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	pause, err := f.Pause(ctx, testCmd, testTenant, testUser, "  bad deploy ")
	if err != nil || !pause.Paused || !pause.PausedAt.Equal(testNow) || pause.PausedAt.Location() != time.UTC || pause.PausedBy != testUser || pause.PauseReason != "bad deploy" {
		t.Fatalf("pause: %+v at %v, %v", pause, pause.PausedAt, err)
	}
	f.store.requireCalls(t, "pause", "pause", "await claims")
	if log := f.logged(); !strings.Contains(log, "event=codeq_queue_paused command=render tenant=tenant-a by=alice reason=\"bad deploy\"") {
		t.Fatalf("log: %s", log)
	}

	// The second pause is told about the first. It waits for the claims too:
	// the first one may have failed before that.
	again, err := f.Pause(ctx, testCmd, testTenant, "bob", "me too")
	if err != nil || again != pause {
		t.Fatalf("pause of a paused queue: %+v, %v; want %+v", again, err, pause)
	}
	f.store.requireCalls(t, "second pause", "pause", "await claims")
	if log := f.logged(); log != "" {
		t.Fatalf("a pause that changed nothing was logged: %s", log)
	}
	for failing, calls := range map[string][]string{"pause": {"pause"}, "await claims": {"pause", "await claims"}} {
		f.store.failing = failing
		if pause, err := f.Pause(ctx, testCmd, testTenant, testUser, ""); !errors.Is(err, errBroken) || pause.Paused {
			t.Fatalf("pause with a failing %q: %+v, %v", failing, pause, err)
		}
		f.store.requireCalls(t, failing, calls...)
	}
}

func TestResumeTellsTheSubscriptionsOfTasksThatWait(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	pause := func() {
		t.Helper()
		if _, err := f.Pause(ctx, testCmd, testTenant, testUser, ""); err != nil {
			t.Fatal(err)
		}
		f.store.calls = nil
		f.logged()
	}
	resume := func(ctx context.Context) {
		t.Helper()
		if err := f.Resume(ctx, testCmd, testTenant, "bob", "fixed"); err != nil {
			t.Fatal(err)
		}
	}

	resume(ctx)
	f.store.requireCalls(t, "resume of a queue that is not paused", "resume")
	if log := f.logged(); log != "" {
		t.Fatalf("a resume that changed nothing was logged: %s", log)
	}

	pause()
	resume(ctx)
	f.store.requireCalls(t, "resume of an empty queue", "resume", "list")
	if log := f.logged(); !strings.Contains(log, "event=codeq_queue_resumed command=render tenant=tenant-a by=bob reason=fixed") || !strings.Contains(log, "pausedBy=alice") {
		t.Fatalf("log: %s", log)
	}

	f.store.ready = 3
	pause()
	resume(ctx)
	f.store.requireCalls(t, "resume of a queue with tasks", "resume", "list", "notify")

	// The one who asked leaves as soon as the queue is resumed.
	pause()
	gone, leave := context.WithCancel(ctx)
	leave()
	resume(gone)
	f.store.requireCalls(t, "resume by somebody who left", "resume", "list", "notify")
	if f.store.listCtx.Err() != nil {
		t.Fatal("the notification ends with the request")
	}

	// The queue is resumed, whatever comes of the notification.
	pause()
	f.store.failing = "list"
	resume(ctx)
	f.store.requireCalls(t, "resume with a failing listing", "resume", "list")
	if log := f.logged(); !strings.Contains(log, "event=codeq_queue_resume_not_notified") {
		t.Fatalf("log: %s", log)
	}
	f.store.failing = "resume"
	if err := f.Resume(ctx, testCmd, testTenant, testUser, ""); !errors.Is(err, errBroken) {
		t.Fatalf("resume with a failing store: %v", err)
	}
	f.store.requireCalls(t, "resume with a failing store", "resume")
}

func TestPurge(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	f.store.purge = domain.QueuePurge{Purged: 3, Remaining: true}
	for asked, passed := range map[int]int{0: DefaultPurgeLimit, 1: 1, MaxPurgeLimit: MaxPurgeLimit} {
		out, err := f.Purge(ctx, testCmd, testTenant, testUser, domain.QueueStateDelayed, asked)
		if err != nil || *out != f.store.purge {
			t.Fatalf("purge with limit %d: %+v, %v", asked, out, err)
		}
		if f.store.purgeLimit != passed || f.store.purgeState != domain.QueueStateDelayed {
			t.Fatalf("limit %d: the storage purged %d of %s, want %d", asked, f.store.purgeLimit, f.store.purgeState, passed)
		}
	}
	if log := f.logged(); strings.Count(log, "event=codeq_queue_purged command=render tenant=tenant-a by=alice state=delayed purged=3 remaining=true") != 3 {
		t.Fatalf("log: %s", log)
	}
	f.store.purge = domain.QueuePurge{}
	if _, err := f.Purge(ctx, testCmd, testTenant, testUser, domain.QueueStateReady, 5); err != nil {
		t.Fatal(err)
	}
	if log := f.logged(); log != "" {
		t.Fatalf("a purge that removed nothing was logged: %s", log)
	}

	f.store.calls = nil
	for _, limit := range []int{-1, MaxPurgeLimit + 1} {
		if _, err := f.Purge(ctx, testCmd, testTenant, testUser, domain.QueueStateReady, limit); !errors.Is(err, domain.ErrInvalidPurgeLimit) {
			t.Errorf("limit %d: %v", limit, err)
		}
	}
	for _, state := range []domain.QueueState{"", "Ready", domain.QueueStateInProgress, "completed"} {
		if _, err := f.Purge(ctx, testCmd, testTenant, testUser, state, 5); !errors.Is(err, domain.ErrInvalidPurgeState) {
			t.Errorf("state %q: %v", state, err)
		}
	}
	f.store.requireCalls(t, "refused purges")
	f.store.failing = "purge"
	if out, err := f.Purge(ctx, testCmd, testTenant, testUser, domain.QueueStateReady, 5); !errors.Is(err, errBroken) || out != nil {
		t.Fatalf("purge with a failing store: %+v, %v", out, err)
	}
}

// The audit trail gets the reason, the state and whether there is more. A call
// that changed nothing leaves no record.
func TestWhatTheAuditTrailIsTold(t *testing.T) {
	f := newFixture()
	f.store.purge = domain.QueuePurge{Purged: 3, Remaining: true}
	pause := func(reason string) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := f.Pause(ctx, testCmd, testTenant, testUser, reason)
			return err
		}
	}
	resume := func(reason string) func(context.Context) error {
		return func(ctx context.Context) error { return f.Resume(ctx, testCmd, testTenant, testUser, reason) }
	}
	for _, tc := range []struct {
		name   string
		act    func(context.Context) error
		detail string // "" stands for no record
	}{
		{"pause", pause("  bad deploy "), `{"reason":"bad deploy"}`},
		{"pause a paused queue", pause("me too"), ""},
		{"resume", resume(" "), "null"},
		{"resume a queue that is not paused", resume("fixed"), ""},
		{"purge", func(ctx context.Context) error {
			_, err := f.Purge(ctx, testCmd, testTenant, testUser, domain.QueueStateDelayed, 5)
			return err
		}, `{"remaining":true,"state":"delayed"}`},
	} {
		entry := audit.Open(audit.Subject{TenantID: testTenant}, true, time.Now)
		if err := tc.act(audit.NewContext(t.Context(), entry)); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		record, verdict := entry.Close(audit.Answer{})
		detail, err := json.Marshal(record.Detail)
		if err != nil {
			t.Fatal(err)
		}
		if told := verdict != audit.Silent; told != (tc.detail != "") || told && string(detail) != tc.detail {
			t.Errorf("%s: verdict %d with detail %s, want %q", tc.name, verdict, detail, tc.detail)
		}
	}
}

func TestReasonIsBounded(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	// Characters count, not bytes.
	longest := strings.Repeat("ç", MaxReasonLength)
	if pause, err := f.Pause(ctx, testCmd, testTenant, testUser, " "+longest+" "); err != nil || pause.PauseReason != longest {
		t.Fatalf("the longest reason: %v", err)
	}
	f.store.calls = nil
	_, pauseErr := f.Pause(ctx, testCmd, testTenant, testUser, longest+"!")
	resumeErr := f.Resume(ctx, testCmd, testTenant, testUser, longest+"!")
	for what, err := range map[string]error{"pause": pauseErr, "resume": resumeErr} {
		if domain.CodeOf(err) != domain.ErrInvalidRequest.Code || !strings.Contains(err.Error(), "500") {
			t.Errorf("%s with a longer reason: %v", what, err)
		}
	}
	f.store.requireCalls(t, "refused reasons")
}

// Nothing is written while a node of the cluster may not know the records.
func TestNothingHappensBeforeTheClusterIsUpgraded(t *testing.T) {
	ctx := context.Background()
	f := newFixture()
	if err := f.Available(); err != nil {
		t.Fatalf("available: %v", err)
	}
	f.unavailable = domain.ErrFeatureUnavailable.Withf("a node runs an older release")
	_, pauseErr := f.Pause(ctx, testCmd, testTenant, testUser, "")
	_, purgeErr := f.Purge(ctx, testCmd, testTenant, testUser, domain.QueueStateReady, 5)
	for what, err := range map[string]error{
		"available": f.Available(),
		"pause":     pauseErr,
		"resume":    f.Resume(ctx, testCmd, testTenant, testUser, ""),
		"purge":     purgeErr,
	} {
		if !errors.Is(err, f.unavailable) {
			t.Errorf("%s: %v", what, err)
		}
	}
	f.store.requireCalls(t, "operations of a cluster that is not upgraded")
	f.unavailable = nil // the answer is not remembered
	if _, err := f.Pause(ctx, testCmd, testTenant, testUser, ""); err != nil {
		t.Fatalf("pause after the upgrade: %v", err)
	}
}
