package remote

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestStaticToken(t *testing.T) {
	tokens := NewTokens(" secret\n", nil)
	if got, err := tokens.Get(t.Context()); err != nil || got != "secret" {
		t.Fatalf("got %q, %v; want the token without the white space of its file", got, err)
	}
	if tokens.Refused("secret") {
		t.Error("there is another token without a source")
	}
}

// numbered is a source whose tokens are t1, t2 and so on. It notes what it was told.
type numbered struct {
	mu      sync.Mutex
	refused []string
}

func (n *numbered) token(_ context.Context, refused string) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.refused = append(n.refused, refused)
	return "t" + strconv.Itoa(len(n.refused)), nil
}

func TestSourceIsAskedOnceForManyRequests(t *testing.T) {
	var source numbered
	tokens := NewTokens("", source.token)
	getAll := func(want string) {
		t.Helper()
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if got, err := tokens.Get(t.Context()); err != nil || got != want {
					t.Errorf("got %q, %v; want %q", got, err, want)
				}
			})
		}
		wg.Wait()
	}
	getAll("t1")
	for range 20 { // each of them comes back refused
		if !tokens.Refused("t1") {
			t.Error("a source has no other token")
		}
	}
	getAll("t2")
	if want := []string{"", "t1"}; !slices.Equal(source.refused, want) {
		t.Errorf("the source was told %q, want %q", source.refused, want)
	}
}

func TestSourceWithoutAToken(t *testing.T) {
	broken := errors.New("the vault is sealed")
	answers := map[string]struct {
		token string
		err   error
		check func(error) bool
	}{
		"an error":        {err: broken, check: func(err error) bool { return errors.Is(err, broken) }},
		"no token":        {token: " ", check: func(err error) bool { return errors.Is(err, errNoToken) }},
		"the refused one": {token: "old", check: func(err error) bool { return errors.Is(err, domain.ErrUnauthorized) }},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			next := "old"
			var err error
			tokens := NewTokens("", func(context.Context, string) (string, error) { return next, err })
			if _, err := tokens.Get(t.Context()); err != nil {
				t.Fatal(err)
			}
			tokens.Refused("old")
			next, err = answer.token, answer.err
			_, got := tokens.Get(t.Context())
			if !answer.check(got) {
				t.Errorf("got %v", got)
			}
			if verdict, _ := Judge(got); verdict != Refused {
				t.Errorf("the verdict is %v, want Refused", verdict)
			}
			// The source can have one the next time.
			next, err = "new", nil
			if got, err := tokens.Get(t.Context()); err != nil || got != "new" {
				t.Errorf("then got %q, %v", got, err)
			}
		})
	}
}

func TestARequestDoesNotWaitForTheSourceOfAnother(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	tokens := NewTokens("", func(context.Context, string) (string, error) {
		close(asked)
		<-release
		return "late", nil
	})
	var wg sync.WaitGroup
	wg.Go(func() {
		if got, err := tokens.Get(t.Context()); err != nil || got != "late" {
			t.Errorf("got %q, %v", got, err)
		}
	})
	<-asked
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tokens.Get(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want the end of the context", err)
	}
	close(release)
	wg.Wait()
}
