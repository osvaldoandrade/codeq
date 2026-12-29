package producerclient

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// inOrder reports whether an ID begins with the time, as a UUID of version 7 does.
func inOrder(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.Version() == 7
}

// A create can be sent again under a key that the client adds when the request has none.
func TestTheKeyOfACreate(t *testing.T) {
	for name, c := range map[string]struct {
		req             CreateRequest
		taskID, idemKey bool // that the client has chosen
	}{
		"no key":                          {CreateRequest{}, true, false},
		"an ID":                           {CreateRequest{TaskID: "a"}, false, false},
		"an idempotency key":              {CreateRequest{IdempotencyKey: "a"}, false, false},
		"a deduplication key":             {CreateRequest{DeduplicationKey: "a"}, false, false},
		"a concurrency key":               {CreateRequest{ConcurrencyKey: "a"}, false, true},
		"a concurrency key and an ID":     {CreateRequest{ConcurrencyKey: "a", TaskID: "b"}, false, false},
		"a concurrency key and one of it": {CreateRequest{ConcurrencyKey: "a", IdempotencyKey: "b"}, false, false},
	} {
		c.req.Command = "WORK"
		one, other := newCreate(c.req), newCreate(c.req)
		if one.err != nil {
			t.Errorf("%s: %v", name, one.err)
		}
		if chosen := one.TaskID != c.req.TaskID; chosen != c.taskID || chosen && (one.TaskID == other.TaskID || !inOrder(one.TaskID)) {
			t.Errorf("%s: the IDs of two tasks are %q and %q", name, one.TaskID, other.TaskID)
		}
		if chosen := one.IdempotencyKey != c.req.IdempotencyKey; chosen != c.idemKey || chosen && (one.IdempotencyKey == other.IdempotencyKey || !inOrder(one.IdempotencyKey)) {
			t.Errorf("%s: the keys of two tasks are %q and %q", name, one.IdempotencyKey, other.IdempotencyKey)
		}
	}
}

// What cannot reach the server as it is is refused before it is sent. A URL can hold a
// password, so no error repeats a text.
func TestACreateThatIsNotSent(t *testing.T) {
	const broken = "secret\xff"
	for want, req := range map[string]CreateRequest{
		"the payload is not JSON":                {Payload: []byte(`{"a":`)},
		"the payload is null":                    {Payload: []byte(" null\n")},
		"the command is not UTF-8":               {Command: broken},
		"the webhook is not UTF-8":               {Webhook: broken},
		"the task ID is not UTF-8":               {TaskID: broken},
		"the idempotency key is not UTF-8":       {IdempotencyKey: broken},
		"the deduplication key is not UTF-8":     {DeduplicationKey: broken},
		"the concurrency key is not UTF-8":       {ConcurrencyKey: broken},
		"the trace parent is not UTF-8":          {TraceParent: broken},
		"the trace state is not UTF-8":           {TraceState: broken},
		`the metadata "tenant" is not UTF-8`:     {Metadata: map[string]string{"tenant": broken}},
		`the metadata "tenant\xff" is not UTF-8`: {Metadata: map[string]string{"tenant\xff": "a"}},
		"":                                       {Payload: []byte(" [1] ")},
	} {
		got := newCreate(req).result()
		if want == "" {
			if got.Err != nil {
				t.Errorf("a create was refused: %v", got.Err)
			}
			continue
		}
		if !errors.Is(got.Err, domain.ErrInvalidRequest) || got.Err.Error() != "producerclient: invalid_request: "+want || got.TaskID != "" {
			t.Errorf("the create returned %q, %v, want %s", got.TaskID, got.Err, want)
		}
	}
}

// Every field of a request has to reach the server, over both transports.
func TestNoFieldIsForgotten(t *testing.T) {
	everyField(t, CreateRequest{TaskID: "t", Payload: []byte(`{}`)}, func(req CreateRequest) (proto.Message, string) {
		r := &create{CreateRequest: req}
		return taskOf(r), string(encoded(bodyOf(r)))
	})
	everyField(t, PublishRequest{Topic: "t", Payload: []byte(`{}`)}, func(req PublishRequest) (proto.Message, string) {
		r := messageRequest(&req)
		return messageOf(1, &req), r.Path + string(r.Body)
	})
}

// everyField gives one field after the other another value than base has, and wants to see that
// in both forms in which the request is sent.
func everyField[T any](t *testing.T, base T, forms func(T) (overStream proto.Message, overHTTP string)) {
	t.Helper()
	streamed, posted := forms(base)
	fields := reflect.TypeFor[T]()
	for i := range fields.NumField() {
		req := base
		switch field := reflect.ValueOf(&req).Elem().Field(i).Addr().Interface().(type) {
		case *string:
			*field = "x"
		case *int:
			*field = 3
		case *[]byte:
			*field = []byte(`{"a":1}`)
		case *time.Time:
			*field = time.Now()
		case *map[string]string:
			*field = map[string]string{"a": "b"}
		default:
			t.Fatalf("a request has a %T", field)
		}
		name := fields.Name() + "." + fields.Field(i).Name
		gotStreamed, gotPosted := forms(req)
		if proto.Equal(gotStreamed, streamed) {
			t.Errorf("%s does not go over a stream", name)
		}
		if gotPosted == posted {
			t.Errorf("%s does not go over HTTP", name)
		}
	}
}

// A payload stays as it is, and a time is in UTC.
func TestTheBodyOfACreate(t *testing.T) {
	at := time.Date(2027, 1, 2, 3, 4, 5, 600, time.FixedZone("", 3600))
	r := newCreate(CreateRequest{Command: "WORK", TaskID: "a", Payload: []byte(`{"html":"<b>&</b>","n":9007199254740993}`), RunAt: at})
	want := `{"command":"WORK","payload":{"html":"<b>&</b>","n":9007199254740993},"runAt":"2027-01-02T02:04:05.0000006Z","taskId":"a"}`
	if got := strings.TrimSpace(string(encoded(bodyOf(r)))); got != want {
		t.Errorf("the body is %s, want %s", got, want)
	}
	if got := taskOf(r); !got.RunAt.AsTime().Equal(at) || string(got.Payload) != string(r.Payload) || got.ExpiresAt != nil {
		t.Errorf("the task is %v", got)
	}
}

// Those that no leader took, or that may have been created, are sent again. One is not,
// when a later one with its concurrency key exists or may exist: it would run after that.
func TestWhichCreatesAreSentAgain(t *testing.T) {
	fails := map[string]error{
		"ok": nil, "none": domain.ErrLeaderUnavailable, "maybe": domain.ErrInternal, "full": domain.ErrQueueFull, "never": domain.ErrInvalidRequest,
	}
	for name, c := range map[string]struct {
		answers string // of creates with a key that is the letter after the slash
		again   []int
	}{
		"all created":                 {"ok ok/a ok/a", nil},
		"refused":                     {"ok full never/a", nil},
		"no leader":                   {"none none/a none/a", []int{0, 1, 2}},
		"no leader for one":           {"ok none ok", []int{1}},
		"may exist":                   {"maybe maybe/a", []int{0, 1}},
		"before one that exists":      {"none/a ok/a", nil},
		"before one that may exist":   {"none/a maybe/a", []int{1}},
		"both may exist":              {"maybe/a maybe/a", []int{1}},
		"behind one that exists":      {"ok/a none/a", []int{1}},
		"before one with another key": {"none/a ok/b", []int{0}},
		"before one without a key":    {"none ok", []int{0}},
		"before one that was refused": {"none/a never/a full/a", []int{0}},
		"some of a line":              {"none/a none/a ok/a none/a none/a", []int{3, 4}},
		"two lines":                   {"none/a none/b ok/a none/b", []int{1, 3}},
		"before one that was refused, but may exist": {"none/a unclear/a", nil},
	} {
		var creates []*create
		for _, answer := range strings.Fields(c.answers) {
			what, key, _ := strings.Cut(answer, "/")
			r := &create{CreateRequest: CreateRequest{Command: "WORK", ConcurrencyKey: key}}
			if what == "unclear" {
				r.unclear, what = true, "full"
			}
			r.answered("t", fails[what])
			creates = append(creates, r)
		}
		left, first := again(creates)
		var got []int
		for _, r := range left {
			got = append(got, slices.Index(creates, r))
		}
		if !slices.Equal(got, c.again) || (first == nil) != (len(left) == 0) || first != nil && !errors.Is(first, left[0].err) {
			t.Errorf("%s: %v are sent again because of %v, want %v", name, got, first, c.again)
		}
	}
	// The same key of another command is another line.
	one, other := &create{CreateRequest: CreateRequest{Command: "A", ConcurrencyKey: "a"}}, &create{CreateRequest: CreateRequest{Command: "B", ConcurrencyKey: "a"}}
	one.answered("", domain.ErrLeaderUnavailable)
	other.answered("t", nil)
	if left, _ := again([]*create{one, other}); len(left) != 1 {
		t.Error("a create waits for one of another command")
	}
}
