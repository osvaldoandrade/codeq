package producerclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// These tests are about what a producer does with a real server, and run with every
// transport. The tests of what it does when
// the server fails are in the package of the client.

// Every field of a request reaches the task in the same way.
func TestWhatATaskIs(t *testing.T) {
	const trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t, func(cfg *node.Settings) {
				cfg.PersistenceConfig = json.RawMessage(strings.Replace(string(cfg.PersistenceConfig), "}", `,"fsyncOnCommit":true}`, 1))
			})
			c := s.client(connect, producerclient.Config{})
			id := s.produce(c, producerclient.CreateRequest{
				Payload: []byte(`{"b":[9007199254740993,"<é>"],"a":1.50}`), Priority: 3, Webhook: "https://example.com/hook", MaxAttempts: 4, MaxDeferrals: 9,
				IdempotencyKey: "order-1", ConcurrencyKey: "k", ConcurrencyLimit: 2, Metadata: map[string]string{"owner": "ws-1"}, TraceParent: trace, TraceState: "a=1",
			})
			got, err := c.Get(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			want := domain.Task{
				ID: id, Command: command, Payload: got.Payload, Priority: 3, Webhook: "https://example.com/hook", Metadata: map[string]string{"owner": "ws-1"},
				TraceParent: trace, TraceState: "a=1", Status: domain.StatusPending, MaxAttempts: 4, MaxDeferrals: 9, TenantID: "dev-tenant", ConcurrencyKey: "k", ConcurrencyLimit: 2,
				CreatedAt: got.CreatedAt, UpdatedAt: got.UpdatedAt, LastKnownLocation: got.LastKnownLocation,
			}
			if !reflect.DeepEqual(*got, want) {
				t.Errorf("the task is\n%+v, want\n%+v", *got, want)
			}
			if !sameJSON(got.Payload, `{"b":[9007199254740993,"<é>"],"a":1.50}`) {
				t.Errorf("the payload is %s", got.Payload)
			}
			if again := s.produce(c, producerclient.CreateRequest{IdempotencyKey: "order-1", ConcurrencyKey: "k"}); again != id {
				t.Errorf("a create with the same key made the task %s, and not %s again", again, id)
			}

			for what, req := range map[string]producerclient.CreateRequest{
				"in an hour": {DelaySeconds: 3600}, "at a time": {RunAt: time.Now().Add(time.Hour)},
			} {
				if task := s.Task(s.produce(c, req)); task.LastKnownLocation != domain.LocationDelayed {
					t.Errorf("a task that runs %s is %s", what, task.LastKnownLocation)
				}
			}

			waits := s.produce(c, producerclient.CreateRequest{Command: "SYNC", DeduplicationKey: "mail"})
			if task := s.Task(waits); task.DeduplicationKey != "mail" || task.Payload != `{}` {
				t.Errorf("the task is %+v", task)
			}
			if other := s.produce(c, producerclient.CreateRequest{Command: "SYNC", DeduplicationKey: "mail"}); other != waits {
				t.Errorf("a create with the same deduplication key made the task %s", other)
			}

			if status := s.Call(http.MethodPut, "/admin/topics/logs", `{"priorityTiers":[0],"maxAttempts":3,"retentionSeconds":86400,"absoluteExpiry":true}`, nil); status != http.StatusCreated {
				t.Fatalf("put the topic: %d", status)
			}
			deadline := time.Now().Add(time.Hour)
			if task := s.Task(s.produce(c, producerclient.CreateRequest{Command: "logs", ExpiresAt: deadline})); task.ExpiresAt == nil || !task.ExpiresAt.Equal(deadline) {
				t.Errorf("the task expires at %v, want %v", task.ExpiresAt, deadline)
			}
		})
	}
}

func sameJSON(a, b string) bool {
	var values [2]any
	for i, text := range []string{a, b} {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if decoder.Decode(&values[i]) != nil {
			return false
		}
	}
	return reflect.DeepEqual(values[0], values[1])
}

// A refusal has the code of the server, and says whether it passes.
func TestWhatTheServerRefuses(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t, func(cfg *node.Settings) {
				cfg.Limits.MaxQueuedPerQueue, cfg.Limits.MaxBodyBytes, cfg.Limits.MaxCreateBatch = 2, 1<<20, 3
			})
			c := s.client(connect, producerclient.Config{})
			for what, tc := range map[string]struct {
				req  producerclient.CreateRequest
				want error
				text string
			}{
				"no command":      {producerclient.CreateRequest{}, domain.ErrInvalidRequest, "ommand"},
				"a wrong command": {producerclient.CreateRequest{Command: "a/b"}, domain.ErrInvalidRequest, "'command'"},
				"a wrong ID":      {producerclient.CreateRequest{Command: command, TaskID: "a/b"}, domain.ErrInvalidRequest, "'taskId'"},
				"two keys":        {producerclient.CreateRequest{Command: command, TaskID: "a", IdempotencyKey: "b"}, domain.ErrInvalidRequest, "mutually exclusive"},
				"no URL":          {producerclient.CreateRequest{Command: command, Webhook: "ftp://example.com"}, domain.ErrInvalidRequest, "'webhook'"},
				"a limit alone":   {producerclient.CreateRequest{Command: command, ConcurrencyLimit: 3}, domain.ErrInvalidRequest, "concurrencyLimit"},
				"too much":        {producerclient.CreateRequest{Command: command, Payload: []byte(`"` + strings.Repeat("x", 1<<20) + `"`)}, domain.ErrPayloadTooLarge, ""},
				"a deadline":      {producerclient.CreateRequest{Command: command, ExpiresAt: time.Now().Add(time.Hour)}, domain.ErrInvalidRequest, "expiresAt"},
			} {
				id, err := c.Produce(t.Context(), tc.req)
				if !errors.Is(err, tc.want) || errors.Is(err, domain.ErrOutcomeUnknown) || !strings.Contains(fmt.Sprint(err), tc.text) || id != "" {
					t.Errorf("%s: Produce returned %q, %v, want %v about %s", what, id, err, tc.want, tc.text)
				}
			}

			// A batch over a limit is refused whole. The result of each request says so.
			four := slices.Repeat([]producerclient.CreateRequest{{Command: command}}, 4)
			results, err := c.ProduceBatch(t.Context(), four)
			if !errors.Is(err, domain.ErrInvalidRequest) || len(results) != 4 || !errors.Is(results[3].Err, domain.ErrInvalidRequest) || s.waiting() != 0 {
				t.Errorf("a batch over the limit returned %v, %v, and %d tasks wait", results, err, s.waiting())
			}

			// The queue has room for two tasks.
			results, err = c.ProduceBatch(t.Context(), four[:3])
			if !errors.Is(err, domain.ErrQueueFull) || len(results) != 3 || results[0].Err != nil || results[1].Err != nil || !errors.Is(results[2].Err, domain.ErrQueueFull) || results[2].TaskID != "" {
				t.Errorf("a batch for a queue that gets full returned %v, %v", results, err)
			}
			_, err = c.Produce(t.Context(), producerclient.CreateRequest{Command: command})
			if after, passes := domain.RetryAfter(err); !errors.Is(err, domain.ErrQueueFull) || !passes || after != 5*time.Second {
				t.Errorf("a full queue returned %v, which passes = %v after %v", err, passes, after)
			}
		})
	}
}

// The tasks of a batch are created in its order, and one that is refused has a result of
// its own.
func TestABatch(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			c := s.client(connect, producerclient.Config{})
			reqs := make([]producerclient.CreateRequest, 100)
			for i := range reqs {
				reqs[i] = producerclient.CreateRequest{Command: command, TaskID: fmt.Sprintf("t-%d", i), Payload: fmt.Appendf(nil, `{"i":%d}`, i)}
			}
			reqs[7].Webhook = "nowhere"
			results, err := c.ProduceBatch(t.Context(), reqs)
			if !errors.Is(err, domain.ErrInvalidRequest) || !strings.Contains(err.Error(), "1 of 100 creates failed, first that of request 7") {
				t.Errorf("ProduceBatch returned %v", err)
			}
			for i, result := range results {
				if i == 7 {
					if result.TaskID != "" || !errors.Is(result.Err, domain.ErrInvalidRequest) {
						t.Errorf("result 7 is %+v", result)
					}
					continue
				}
				if want := fmt.Sprintf("t-%d", i); result.TaskID != want || result.Err != nil {
					t.Fatalf("result %d is %+v, want %s", i, result, want)
				}
				if got := s.claim(); got != result.TaskID {
					t.Fatalf("a worker got %s after %d tasks, want %s", got, i, result.TaskID)
				}
			}
		})
	}
}

// However often the connection breaks, each create makes one task, and Produce returns its
// ID.
func TestEachTaskIsCreatedOnce(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			c := s.client(connect, producerclient.Config{})
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			const producers, each = 8, 25
			var mu sync.Mutex
			ids := map[string]bool{}
			created := func(id string, err error) {
				mu.Lock()
				defer mu.Unlock()
				if err != nil || id == "" || ids[id] {
					t.Errorf("a create returned %q, %v, and somebody has got that ID already: %v", id, err, ids[id])
				}
				ids[id] = true
				if len(ids)%5 == 0 {
					s.Net.Cut() // while the others create theirs
				}
			}
			var working sync.WaitGroup
			for p := range producers {
				working.Go(func() {
					for i := range each {
						req := producerclient.CreateRequest{Command: command, Payload: fmt.Appendf(nil, `{"p":%d,"i":%d}`, p, i)}
						switch i % 4 {
						case 0:
							req.IdempotencyKey = fmt.Sprintf("%d-%d", p, i)
						case 1:
							req.ConcurrencyKey = strconv.Itoa(p)
						case 2:
							results, _ := c.ProduceBatch(ctx, []producerclient.CreateRequest{req, req, req})
							for _, r := range results {
								created(r.TaskID, r.Err)
							}
							continue
						}
						created(c.Produce(ctx, req))
					}
				})
			}
			working.Wait()
			if waiting := s.waiting(); waiting != len(ids) {
				t.Errorf("%d tasks wait, and the producers have the IDs of %d", waiting, len(ids))
			}
		})
	}
}

// A message becomes a task for every subscription that accepts it, and each of these has all
// that the message has.
func TestWhatAMessageBecomes(t *testing.T) {
	const trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	eu := map[string]string{"region": "eu"}
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			s.makeOrders()
			c := s.client(connect, producerclient.Config{})
			message := producerclient.PublishRequest{
				Topic: orders, MessageID: "order-1", Payload: []byte(`{"n":9007199254740993,"html":"<é>"}`), Metadata: eu, Priority: 3, Webhook: "https://example.com/hook",
				MaxAttempts: 4, MaxDeferrals: 9, ConcurrencyKey: "k", ConcurrencyLimit: 2, TraceParent: trace, TraceState: "a=1",
			}
			for _, what := range []string{"the first time", "again"} {
				if got, err := c.Publish(t.Context(), message); got != (producerclient.Published{MessageID: "order-1", Tasks: 2}) || err != nil {
					t.Errorf("Publish returned %+v, %v %s", got, err, what)
				}
			}
			for _, subscription := range []string{"billing", "eu"} {
				got, err := c.Get(t.Context(), "order-1:"+subscription)
				if err != nil {
					t.Fatal(err)
				}
				want := domain.Task{
					ID: "order-1:" + subscription, Command: domain.Command(orders + ":" + subscription), MessageID: "order-1", Subscription: subscription, Recipients: [][]string{{"billing", "eu"}}, Payload: got.Payload, Priority: 3,
					Webhook: "https://example.com/hook", Metadata: eu, TraceParent: trace, TraceState: "a=1", Status: domain.StatusPending, MaxAttempts: 4, MaxDeferrals: 9, TenantID: "dev-tenant",
					ConcurrencyKey: "k", ConcurrencyLimit: 2, CreatedAt: got.CreatedAt, UpdatedAt: got.UpdatedAt, LastKnownLocation: got.LastKnownLocation,
				}
				if !reflect.DeepEqual(*got, want) {
					t.Errorf("the task is\n%+v, want\n%+v", *got, want)
				}
				if !sameJSON(got.Payload, string(message.Payload)) {
					t.Errorf("the payload is %s", got.Payload)
				}
				if waiting := s.waitingIn(orders + ":" + subscription); waiting != 1 {
					t.Errorf("%d tasks wait for %s", waiting, subscription)
				}
			}

			// The rest is up to the server and the client: an ID, a payload, and how often each
			// subscription delivers.
			got, err := c.Publish(t.Context(), producerclient.PublishRequest{Topic: orders})
			if err != nil || got.Tasks != 1 || !domain.ValidTaskID(got.MessageID) {
				t.Fatalf("Publish returned %+v, %v", got, err)
			}
			if task := s.Task(got.MessageID + ":billing"); task.Payload != `{}` || task.MaxAttempts != 7 {
				t.Errorf("the task is %+v", task)
			}
			for what, req := range map[string]producerclient.PublishRequest{
				"in an hour": {Topic: orders, DelaySeconds: 3600}, "at a time": {Topic: orders, RunAt: time.Now().Add(time.Hour)},
			} {
				got, err := c.Publish(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				if task := s.Task(got.MessageID + ":billing"); task.LastKnownLocation != domain.LocationDelayed {
					t.Errorf("the task of a message %s is %s", what, task.LastKnownLocation)
				}
			}
		})
	}
}

// The server refuses a message as it refuses a create. Nothing is stored then, and there is
// no ID to repeat it with.
func TestAMessageThatIsRefused(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t, func(cfg *node.Settings) { cfg.Limits.MaxQueuedPerQueue, cfg.Limits.MaxBodyBytes = 1, 1<<20 })
			s.makeOrders()
			if status := s.Call(http.MethodPut, "/admin/topics/nobody", `{"priorityTiers":[0],"maxAttempts":3,"retentionSeconds":86400}`, nil); status != http.StatusCreated {
				t.Fatalf("put the topic: %d", status)
			}
			c := s.client(connect, producerclient.Config{})
			if got, err := c.Publish(t.Context(), producerclient.PublishRequest{Topic: "nobody", MessageID: "a"}); got != (producerclient.Published{MessageID: "a"}) || err != nil {
				t.Errorf("a message to nobody returned %+v, %v", got, err)
			}
			if got, err := c.Publish(t.Context(), producerclient.PublishRequest{Topic: orders, MessageID: "a"}); got.Tasks != 1 || err != nil {
				t.Fatalf("Publish returned %+v, %v", got, err)
			}
			for what, tc := range map[string]struct {
				req  producerclient.PublishRequest
				want error
				text string
			}{
				"no such topic":        {producerclient.PublishRequest{Topic: "unknown"}, domain.ErrNotFound, "topic"},
				"another payload":      {producerclient.PublishRequest{Topic: orders, MessageID: "a", Payload: []byte(`[1]`)}, domain.ErrTaskIDConflict, "payload"},
				"other metadata":       {producerclient.PublishRequest{Topic: orders, MessageID: "a", Metadata: map[string]string{"region": "us"}}, domain.ErrTaskIDConflict, "metadata"},
				"a wrong ID":           {producerclient.PublishRequest{Topic: orders, MessageID: "a/b"}, domain.ErrInvalidRequest, "'messageId'"},
				"no such priority":     {producerclient.PublishRequest{Topic: orders, Priority: 5}, domain.ErrInvalidRequest, "priority"},
				"wrong metadata":       {producerclient.PublishRequest{Topic: orders, Metadata: map[string]string{"codeq.a": "b"}}, domain.ErrInvalidRequest, "metadata"},
				"too much":             {producerclient.PublishRequest{Topic: orders, Payload: []byte(`"` + strings.Repeat("x", 1<<20) + `"`)}, domain.ErrPayloadTooLarge, ""},
				"one queue is full":    {producerclient.PublishRequest{Topic: orders, Metadata: map[string]string{"region": "eu"}}, domain.ErrQueueFull, ""},
				"a queue that is full": {producerclient.PublishRequest{Topic: orders}, domain.ErrQueueFull, ""},
			} {
				got, err := c.Publish(t.Context(), tc.req)
				if got != (producerclient.Published{}) || !errors.Is(err, tc.want) || errors.Is(err, domain.ErrOutcomeUnknown) || !strings.Contains(fmt.Sprint(err), tc.text) {
					t.Errorf("%s: Publish returned %+v, %v, want %v about %s", what, got, err, tc.want, tc.text)
				}
			}
			if billing, eu := s.waitingIn(orders+":billing"), s.waitingIn(orders+":eu"); billing != 1 || eu != 0 {
				t.Errorf("%d tasks wait for billing and %d for eu", billing, eu)
			}
		})
	}
}

// However often the connection breaks, each subscription gets each message once.
func TestEachMessageArrivesOnce(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			s.makeOrders()
			c := s.client(connect, producerclient.Config{})
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			const publishers, each = 8, 25
			var stored atomic.Int64
			var working sync.WaitGroup
			for p := range publishers {
				working.Go(func() {
					for i := range each {
						req := producerclient.PublishRequest{Topic: orders, Payload: fmt.Appendf(nil, `{"p":%d,"i":%d}`, p, i), Metadata: map[string]string{"region": "eu"}}
						if got, err := c.Publish(ctx, req); err != nil || got.Tasks != 2 {
							t.Errorf("Publish returned %+v, %v", got, err)
						}
						if stored.Add(1)%5 == 0 {
							s.Net.Cut() // while the others publish theirs
						}
					}
				})
			}
			working.Wait()
			if billing, eu := s.waitingIn(orders+":billing"), s.waitingIn(orders+":eu"); billing != publishers*each || eu != publishers*each {
				t.Errorf("%d tasks wait for billing and %d for eu, want %d for each", billing, eu, publishers*each)
			}
		})
	}
}

// A call waits for a server that is away.
func TestAServerThatComesBack(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			c := s.client(connect, producerclient.Config{})
			before := s.produce(c, producerclient.CreateRequest{})
			s.Stop()
			var id string
			var record *domain.ResultRecord
			var createErr, readErr error
			var calls sync.WaitGroup
			calls.Go(func() { id, createErr = c.Produce(t.Context(), producerclient.CreateRequest{Command: command}) })
			calls.Go(func() { record, readErr = c.WaitResult(t.Context(), before) })
			time.Sleep(200 * time.Millisecond)
			s.Start()
			s.ends(s.claim(), `{"status":"COMPLETED","result":{"n":1}}`)
			calls.Wait()
			if createErr != nil || s.Task(id).Status == "" {
				t.Errorf("Produce returned %q, %v", id, createErr)
			}
			if readErr != nil || record.TaskID != before {
				t.Errorf("WaitResult returned %+v, %v", record, readErr)
			}
		})
	}
}

func TestACallWithoutAServer(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			c := s.client(connect, producerclient.Config{})
			s.Net.Down(true)
			// Long enough for the client to be waiting for its next try when the time is over,
			// and not in the middle of one: it could not say then that nothing was sent.
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			id, err := c.Produce(ctx, producerclient.CreateRequest{Command: command})
			if id != "" || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrOutcomeUnknown) || !strings.Contains(err.Error(), "the network is down") {
				t.Errorf("Produce returned %q, %v", id, err)
			}
			if _, err := c.Get(ctx, "a"); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Get returned %v", err)
			}
		})
	}
}

func TestCancel(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			c := s.client(connect, producerclient.Config{})
			cancel := func(id string, want domain.TaskStatus, refused error) {
				t.Helper()
				if status, err := c.Cancel(t.Context(), id, "a new order"); status != want || !errors.Is(err, refused) {
					t.Errorf("Cancel returned %q, %v, want %q, %v", status, err, want, refused)
				}
			}
			waits := s.produce(c, producerclient.CreateRequest{})
			for range 2 { // the second time changes nothing
				cancel(waits, domain.StatusCancelled, nil)
			}
			if task := s.Task(waits); task.Status != domain.StatusCancelled {
				t.Errorf("the task is %s", task.Status)
			}
			held := s.produce(c, producerclient.CreateRequest{})
			s.claim()
			cancel(held, domain.StatusInProgress, nil)
			if task := s.Task(held); task.CancelRequestedAt == nil || task.CancelReason != "a new order" {
				t.Errorf("the task is %+v", task)
			}
			s.ends(held, `{"status":"COMPLETED"}`)
			cancel(held, "", domain.ErrTaskAlreadyFinished)
			cancel("nobody", "", domain.ErrTaskNotFound)
			cancel("a/b", "", domain.ErrInvalidRequest)
		})
	}
}

func TestResults(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			c := s.client(connect, producerclient.Config{})
			id := s.produce(c, producerclient.CreateRequest{})
			if record, err := c.Result(t.Context(), id); !errors.Is(err, domain.ErrNotFound) || record != nil {
				t.Errorf("a task that waits has the result %+v, %v", record, err)
			}
			for _, unknown := range []string{"nobody", "", "a/b"} {
				want := domain.ErrTaskNotFound
				if unknown != "nobody" {
					want = domain.ErrInvalidRequest
				}
				_, getErr := c.Get(t.Context(), unknown)
				_, resultErr := c.Result(t.Context(), unknown)
				_, waitErr := c.WaitResult(t.Context(), unknown)
				if !errors.Is(getErr, want) || !errors.Is(resultErr, want) || !errors.Is(waitErr, want) {
					t.Errorf("reading the task %q returned %v, %v and %v, want %v", unknown, getErr, resultErr, waitErr, want)
				}
			}

			type ended struct {
				record *domain.ResultRecord
				err    error
			}
			waits := func(id string) chan ended {
				over := make(chan ended, 1)
				go func() {
					record, err := c.WaitResult(t.Context(), id)
					over <- ended{record, err}
				}()
				return over
			}
			over := waits(id)
			s.claim()
			s.ends(id, `{"status":"COMPLETED","result":{"n":9007199254740993},"artifacts":[]}`)
			if got := <-over; got.err != nil || got.record.TaskID != id || got.record.Result["n"] != json.Number("9007199254740993") || got.record.CompletedAt.IsZero() {
				t.Errorf("WaitResult returned %+v, %v", got.record, got.err)
			}
			if record, err := c.Result(t.Context(), id); err != nil || record.Status != domain.StatusCompleted {
				t.Errorf("Result returned %+v, %v", record, err)
			}

			id = s.produce(c, producerclient.CreateRequest{})
			over = waits(id)
			s.claim()
			s.ends(id, `{"status":"FAILED","error":"no such order","result":{"line":3}}`)
			if got := <-over; !errors.Is(got.err, producerclient.ErrNotCompleted) || got.record.Status != domain.StatusFailed || got.record.Error != "no such order" || got.record.Result["line"] != json.Number("3") {
				t.Errorf("WaitResult returned %+v, %v", got.record, got.err)
			}
		})
	}
}

// A task can end without a result from a worker. Whoever waits for it hears of that at
// once: the server holds the request for longer than this test takes.
func TestATaskThatEndsWithoutAResult(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			c := s.client(connect, producerclient.Config{})
			for want, end := range map[domain.TaskStatus]func(id string) error{
				domain.StatusFailed: func(id string) error {
					s.claim() // the only attempt
					s.Call(http.MethodPost, "/tasks/"+id+"/nack", `{"reason":"no answer"}`, nil)
					return nil
				},
				domain.StatusCancelled: func(id string) error {
					_, err := c.Cancel(t.Context(), id, "a new order")
					return err
				},
			} {
				id := s.produce(c, producerclient.CreateRequest{MaxAttempts: 1})
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				var record *domain.ResultRecord
				var err error
				ended := make(chan struct{})
				go func() { defer close(ended); record, err = c.WaitResult(ctx, id) }()
				if err := end(id); err != nil {
					t.Fatal(err)
				}
				<-ended
				cancel()
				if !errors.Is(err, producerclient.ErrNotCompleted) || record.Status != want {
					t.Errorf("WaitResult returned %+v, %v for a task that is %s", record, err, want)
				}
			}
		})
	}
}

// Close ends the calls that go on, and no call begins after it.
func TestClose(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			c := s.client(connect, producerclient.Config{})
			waits := s.produce(c, producerclient.CreateRequest{DelaySeconds: 3600})
			var calls sync.WaitGroup
			created := make(chan string, 1<<16)
			for range 8 {
				calls.Go(func() {
					for {
						id, err := c.Produce(context.Background(), producerclient.CreateRequest{Command: command})
						if err != nil {
							if !strings.Contains(err.Error(), "the client is closed") || errors.Is(err, context.Canceled) {
								t.Errorf("Produce returned %v", err)
							}
							return
						}
						created <- id
					}
				})
			}
			calls.Go(func() {
				if _, err := c.WaitResult(context.Background(), waits); err == nil || !strings.Contains(err.Error(), "the client is closed") {
					t.Errorf("WaitResult returned %v", err)
				}
			})
			wait.Until(t, suite.Patience, "the producers to begin", func() bool { return len(created) > 100 })
			var closing sync.WaitGroup
			for range 3 {
				closing.Go(func() {
					if err := c.Close(); err != nil {
						t.Error(err)
					}
				})
			}
			closing.Wait()
			calls.Wait()
			if n := s.waiting(); n < len(created) || n > len(created)+8 {
				t.Errorf("%d tasks wait, and the producers know of %d", n, len(created))
			}
			for what, call := range map[string]func() error{
				"Produce": func() error {
					_, err := c.Produce(t.Context(), producerclient.CreateRequest{Command: command})
					return err
				},
				"ProduceBatch": func() error {
					_, err := c.ProduceBatch(t.Context(), make([]producerclient.CreateRequest, 2))
					return err
				},
				"Publish": func() error {
					_, err := c.Publish(t.Context(), producerclient.PublishRequest{Topic: orders})
					return err
				},
				"Cancel":     func() error { _, err := c.Cancel(t.Context(), waits, ""); return err },
				"Get":        func() error { _, err := c.Get(t.Context(), waits); return err },
				"Result":     func() error { _, err := c.Result(t.Context(), waits); return err },
				"WaitResult": func() error { _, err := c.WaitResult(t.Context(), waits); return err },
			} {
				if err := call(); err == nil || !strings.Contains(err.Error(), "the client is closed") {
					t.Errorf("%s returned %v after Close", what, err)
				}
			}
		})
	}
}

// A token that has ended is replaced once. The error of its source is that of the call.
func TestTokens(t *testing.T) {
	for name, connect := range transports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			for what, tc := range map[string]struct {
				tokens []string // that the source returns, and io.ErrUnexpectedEOF after them
				want   error
				asked  []string // with which refused tokens
			}{
				"a good one":            {[]string{token}, nil, []string{""}},
				"one that has ended":    {[]string{"old", token}, nil, []string{"", "old"}},
				"no other one":          {[]string{"old"}, io.ErrUnexpectedEOF, []string{"", "old"}},
				"the same one":          {[]string{"old", "old"}, domain.ErrUnauthorized, []string{"", "old"}},
				"another one that ends": {[]string{"old", "older"}, domain.ErrUnauthorized, []string{"", "old"}},
				"none":                  {nil, io.ErrUnexpectedEOF, []string{""}},
			} {
				var asked []string
				c := s.client(connect, producerclient.Config{TokenSource: func(_ context.Context, refused string) (string, error) {
					asked = append(asked, refused)
					if len(asked) > len(tc.tokens) {
						return "", io.ErrUnexpectedEOF
					}
					return tc.tokens[len(asked)-1], nil
				}})
				if id, err := c.Produce(t.Context(), producerclient.CreateRequest{Command: command}); !errors.Is(err, tc.want) || (id == "") != (tc.want != nil) {
					t.Errorf("%s: Produce returned %q, %v, want %v", what, id, err, tc.want)
				}
				if !slices.Equal(asked, tc.asked) {
					t.Errorf("%s: the source was asked with %q, want %q", what, asked, tc.asked)
				}
			}
		})
	}
}

// Without HTTPBaseURL the client creates and cancels, and says what it needs for the rest.
func TestAClientWithOnlyAStream(t *testing.T) {
	s := startServer(t)
	c, err := producerclient.New(producerclient.Config{Addr: s.Config.ProducerStreamAddr, Token: token, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	id := s.produce(c, producerclient.CreateRequest{})
	if status, err := c.Cancel(t.Context(), id, ""); status != domain.StatusCancelled || err != nil {
		t.Errorf("Cancel returned %q, %v", status, err)
	}
	if _, err := c.WaitResult(t.Context(), id); err == nil || !strings.Contains(err.Error(), "Config.HTTPBaseURL is required") {
		t.Errorf("WaitResult returned %v", err)
	}
}
