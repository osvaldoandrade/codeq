package workerclient

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestASlotAsksAgain: a claim that failed has used up the Ready, so the slot sends
// another one. Its pause doubles with every failure in a row, up to a limit, and a
// task sets it back.
func TestASlotAsksAgain(t *testing.T) {
	const ms, s = time.Millisecond, time.Second
	usual := []time.Duration{50 * ms, 100 * ms, 200 * ms, 400 * ms, 800 * ms, 1600 * ms, 3200 * ms, 5 * s, 5 * s}
	refused := func(code string) func(*serverEnd) { return func(server *serverEnd) { server.refuse(code) } }
	for name, tc := range map[string]struct {
		cfg    Config
		answer func(*serverEnd)
		pauses []time.Duration
	}{
		"another node leads":           {Config{}, refused("leader_unavailable"), usual},
		"the store fails":              {Config{}, refused("internal"), usual},
		"it may have claimed":          {Config{}, refused("outcome_unknown"), usual},
		"a server before v0.6.0":       {Config{}, refused("Internal"), usual},
		"a code of a later server":     {Config{}, refused("not_heard_of"), usual},
		"a batch without tasks":        {Config{BatchSize: 3}, func(server *serverEnd) { server.assign() }, usual},
		"a pause the program has set":  {Config{IdleBackoff: 3 * s}, refused("internal"), []time.Duration{3 * s, 5 * s, 5 * s}},
		"a pause longer than the most": {Config{IdleBackoff: 8 * s}, refused("internal"), []time.Duration{8 * s, 8 * s, 8 * s}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := startWorker(t, tc.cfg, inFull, done)
				server.ready(1)
				for _, task := range []string{"t-1", "t-2"} {
					for i, want := range tc.pauses {
						start := time.Now()
						tc.answer(server)
						server.ready(1)
						if got := time.Since(start); got != want {
							t.Fatalf("a pause of %s after %d failures in a row, want %s", got, i+1, want)
						}
					}
					server.handOut(task)
				}
			})
		})
	}
}

// TestPausesAreSpread: slots that fail together come back one by one. Half of each
// pause is left to chance.
func TestPausesAreSpread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slots, whole = 64, 4 * time.Second
		server := startWorker(t, Config{Concurrency: slots, IdleBackoff: whole}, nil, done)
		server.ready(slots)
		start := time.Now()
		for range slots {
			server.refuse("leader_unavailable")
		}
		pauses := map[time.Duration]bool{}
		for range slots {
			server.ready(1)
			pause := time.Since(start)
			if pause < whole/2 || pause > whole {
				t.Fatalf("a pause of %s, want %s to %s", pause, whole/2, whole)
			}
			pauses[pause] = true
		}
		if len(pauses) < slots*3/4 {
			t.Fatalf("%d slots have only %d different pauses", slots, len(pauses))
		}
	})
}

// TestNoReadyIsLostOrDoubled plays a server that does all that a server can, at
// random: it hands out tasks one by one and in batches, fails claims, and refuses
// messages for the lack of a scope, or because it does not know them. serverEnd
// checks after every step that it never holds more Readys than there are slots. When
// the failures are over, each slot has one there.
func TestNoReadyIsLostOrDoubled(t *testing.T) {
	const slots = 4
	outcomes := []Result{Completed(map[string]any{"ok": true}), Failed("broken"), Nack(1, "busy"), Defer(1, "no room"), Abandon()}
	for seed := range uint64(40) {
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 860))
			batch := 1 + random.IntN(3)
			// A task says how long its handler takes and what it returns.
			server := startWorker(t, Config{Concurrency: slots, BatchSize: batch}, nil, func(_ context.Context, task Task) Result {
				time.Sleep(time.Duration(task.Priority) * time.Millisecond)
				return outcomes[task.Attempts]
			})
			claim := func() {
				if random.IntN(2) == 0 {
					server.refuse([]string{"leader_unavailable", "internal", "outcome_unknown", "Internal"}[random.IntN(4)])
					return
				}
				tasks := make([]*workerpb.Task, random.IntN(batch+1))
				for i := range tasks {
					tasks[i] = &workerpb.Task{Id: "t", Priority: int32(random.IntN(3000)), Attempts: int32(random.IntN(len(outcomes)))}
				}
				server.assignTasks(tasks...)
			}
			hear := func(ev *workerpb.WorkerEvent) {
				if server.take(ev) || random.IntN(3) > 0 {
					return
				}
				code := []string{"forbidden", "PermissionDenied"}[random.IntN(2)]
				if ev.GetDefer() != nil {
					code = "InvalidArgument"
				}
				server.fail(code)
			}
			for range 1000 {
				select {
				case ev := <-server.sent:
					hear(ev)
				case <-time.After(time.Duration(random.IntN(1500)) * time.Millisecond):
					if server.open > 0 {
						claim()
					}
				}
			}
			for quiet := false; !quiet; {
				select {
				case ev := <-server.sent:
					hear(ev)
				case <-time.After(time.Minute): // longer than a pause or a batch
					quiet = true
				}
			}
			if server.open != slots {
				t.Fatalf("seed %d: the server holds %d Readys in the end, want one for each of the %d slots", seed, server.open, slots)
			}
		})
	}
}

// TestAnErrorAboutAnotherMessage: a slot has sent its next Ready when the server
// refuses its result, and the server holds that Ready. If the slot sent another one,
// the server would hold two from then on.
func TestAnErrorAboutAnotherMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		code   string
		result Result
	}{
		"no scope for a result":                    {"forbidden", Completed(map[string]any{"ok": true})},
		"no scope for a nack":                      {"forbidden", Nack(0, "busy")},
		"no scope, from a server before v0.6.0":    {"PermissionDenied", Abandon()},
		"a defer that a server before v0.6.0 gets": {"InvalidArgument", Defer(0, "no room")},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log strings.Builder
				server := startWorker(t, Config{Logger: slog.New(slog.NewTextHandler(&log, nil))}, nil, func(context.Context, Task) Result { return tc.result })
				server.ready(1)
				for _, id := range []string{"t-1", "t-2"} {
					server.assign(id)
					if ev := server.next(); ev.GetReady() != nil {
						t.Fatal("a Ready came before the result")
					}
					server.ready(1)
					server.fail(tc.code)
					server.quiet()
				}
				synctest.Wait()
				if lines := strings.Count(log.String(), "level=WARN"); lines != 2 || !strings.Contains(log.String(), "code="+tc.code+" msg=why") {
					t.Fatalf("logged %q, want a line for each refusal", log.String())
				}
			})
		})
	}
}

// TestAClaimRefusedForGoodEndsRun, whatever its other slots do.
func TestAClaimRefusedForGoodEndsRun(t *testing.T) {
	for code, want := range map[string]*domain.Error{
		"invalid_request":        domain.ErrInvalidRequest,
		"event_type_not_allowed": domain.ErrEventTypeNotAllowed,
		"unauthorized":           domain.ErrUnauthorized,
		"forbidden":              domain.ErrForbidden,
		"PermissionDenied":       nil, // before v0.6.0, whose codes are not those of the API
	} {
		t.Run(code, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := startWorker(t, Config{Concurrency: 3, IdleBackoff: time.Hour}, nil, done)
				server.ready(3)
				server.refuse("internal") // one of the slots is in a pause
				synctest.Wait()
				start := time.Now()
				server.refuse(code)
				err := <-server.ended
				if waited := time.Since(start); waited != 0 {
					t.Errorf("Run ended after %s, want at once", waited)
				}
				if domain.CodeOf(err) != code || want != nil && !errors.Is(err, want) || !strings.Contains(err.Error(), "why") {
					t.Errorf("Run = %v, want an error with that code and its message", err)
				}
			})
		})
	}
}

// TestAPauseDoesNotHoldUpTheEnd of the program or of the stream, and the slot does
// not ask again after it.
func TestAPauseDoesNotHoldUpTheEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(*serverEnd)
		want error
	}{
		"program": {func(server *serverEnd) { server.stop() }, context.Canceled},
		"stream":  {func(server *serverEnd) { close(server.answers) }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := startWorker(t, Config{Concurrency: 2, IdleBackoff: time.Hour}, nil, done)
				server.ready(2)
				server.refuse("internal")
				synctest.Wait()
				start := time.Now()
				tc.end(server)
				if err := <-server.ended; !errors.Is(err, tc.want) {
					t.Errorf("Run = %v, want %v", err, tc.want)
				}
				if waited := time.Since(start); waited != 0 {
					t.Errorf("Run ended after %s, want at once", waited)
				}
				if len(server.sent) > 0 {
					t.Errorf("the worker sent %v after the end", <-server.sent)
				}
			})
		})
	}
}

// TestTheLogOfAnOutage has one line when the slots begin to wait and one when they
// work again, however many they are and however often they ask. Another reason for
// the wait is a line of its own.
func TestTheLogOfAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slots = 8
		var log strings.Builder
		logged := func(want ...string) {
			t.Helper()
			synctest.Wait()
			lines := strings.Split(strings.TrimSuffix(log.String(), "\n"), "\n")
			log.Reset()
			if lines[0] == "" {
				lines = nil
			}
			if len(lines) != len(want) {
				t.Fatalf("logged %q, want %d lines", lines, len(want))
			}
			for i := range want {
				if !strings.Contains(lines[i], want[i]) {
					t.Fatalf("logged %q, want %q", lines[i], want[i])
				}
			}
		}
		server := startWorker(t, Config{Concurrency: slots, Logger: slog.New(slog.NewTextHandler(&log, nil))}, inFull, done)
		server.ready(slots)
		server.handOut("before")
		logged()

		const fail, work = `level=WARN msg="workerclient: claims fail, the slots ask again after a pause" code=`, `level=INFO msg="workerclient: claims work again" failed=`
		for range 2 {
			for range 100 {
				server.refuse("leader_unavailable")
				server.ready(1)
			}
			logged(fail + "leader_unavailable msg=why")
			server.refuse("internal")
			server.ready(1)
			server.refuse("leader_unavailable")
			server.refuse("internal")
			logged(fail + "internal msg=why")

			// Two slots are in a pause, and may be refused again after it.
			time.Sleep(maxIdleBackoff - time.Millisecond)
			server.handOut("too early to tell")
			logged()
			server.ready(2)
			server.handOut("again")
			logged(work + "103 lastFailed=")
			server.handOut("after")
			logged()
		}
	})
}

func TestRefusedAcksAreLoggedWithTheirCode(t *testing.T) {
	refused := &workerpb.ResultAck{TaskId: "t-2", Code: "task_not_in_progress", ErrorMessage: "task_not_in_progress: gone"}
	for name, ev := range map[string]*workerpb.ServerEvent{
		"result":       {Event: &workerpb.ServerEvent_ResultAck{ResultAck: refused}},
		"result batch": {Event: &workerpb.ServerEvent_ResultAckBatch{ResultAckBatch: &workerpb.ResultAckBatch{Acks: []*workerpb.ResultAck{{TaskId: "t-1", Ok: true}, refused}}}},
		"nack":         {Event: &workerpb.ServerEvent_NackAck{NackAck: &workerpb.NackAck{TaskId: "t-2", Code: refused.Code}}},
		"defer":        {Event: &workerpb.ServerEvent_DeferAck{DeferAck: &workerpb.DeferAck{TaskId: "t-2", Code: refused.Code}}},
		"abandon":      {Event: &workerpb.ServerEvent_AbandonAck{AbandonAck: &workerpb.AbandonAck{TaskId: "t-2", Code: refused.Code}}},
		"heartbeat":    {Event: &workerpb.ServerEvent_HeartbeatAck{HeartbeatAck: &workerpb.HeartbeatAck{TaskId: "t-2", Code: refused.Code}}},
	} {
		var log strings.Builder
		s := &session{log: slog.New(slog.NewTextHandler(&log, nil))}
		s.logRefusedAck(ev)
		if lines := strings.Count(log.String(), "\n"); lines != 1 || !strings.Contains(log.String(), "taskId=t-2 code=task_not_in_progress") {
			t.Errorf("%s: log %q, want one line with the task and the code", name, log.String())
		}
	}
	var log strings.Builder
	s := &session{log: slog.New(slog.NewTextHandler(&log, nil))}
	s.logRefusedAck(&workerpb.ServerEvent{Event: &workerpb.ServerEvent_NackAck{NackAck: &workerpb.NackAck{TaskId: "t-1", Ok: true}}})
	if log.Len() != 0 {
		t.Errorf("an accepted message was logged: %s", log.String())
	}
	s.logRefusedAck(&workerpb.ServerEvent{})
	if !strings.Contains(log.String(), "unknown server event") {
		t.Errorf("an event without a type was not logged: %q", log.String())
	}
}
