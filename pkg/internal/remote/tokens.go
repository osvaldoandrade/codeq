package remote

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TokenSource returns the token of a client. refused is the token that the server
// has refused, and empty the first time.
type TokenSource func(ctx context.Context, refused string) (token string, err error)

// Tokens gives the requests of a client their token: always the same one, or that of
// a source, which it asks when it has none and when the server has refused the last.
type Tokens struct {
	source TokenSource
	// turn has room for the one request that asks the source.
	turn chan struct{}

	mu      sync.Mutex
	token   string // empty while the source has to be asked
	refused string
}

// NewTokens returns the tokens of a source or, without one, the static token.
func NewTokens(static string, source TokenSource) *Tokens {
	return &Tokens{source: source, turn: make(chan struct{}, 1), token: strings.TrimSpace(static)}
}

// SourceError is the failure of a TokenSource. No request was sent.
type SourceError struct{ Err error }

func (e *SourceError) Error() string { return "the token source failed: " + e.Err.Error() }

// Unwrap returns the error of the source.
func (e *SourceError) Unwrap() error { return e.Err }

var errNoToken = errors.New("it returned an empty token")

// Get returns the token for the next request. One request at a time asks the source,
// and the others wait for what it gets.
func (t *Tokens) Get(ctx context.Context) (string, error) {
	if token, _ := t.state(); token != "" {
		return token, nil
	}
	select {
	case t.turn <- struct{}{}:
		defer func() { <-t.turn }()
	case <-ctx.Done():
		return "", Ended(ctx)
	}
	token, refused := t.state()
	if token != "" {
		return token, nil
	}
	token, err := t.source(ctx, refused)
	if err != nil {
		return "", &SourceError{Err: err}
	}
	switch token = strings.TrimSpace(token); token {
	case "":
		return "", &SourceError{Err: errNoToken}
	case refused:
		return "", domain.ErrUnauthorized.Withf("the server has refused the token, and the token source returned the same one again")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.token = token
	return token, nil
}

func (t *Tokens) state() (token, refused string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.token, t.refused
}

// Refused says that the server has refused token, and reports whether Get can return
// another one.
func (t *Tokens) Refused(token string) bool {
	if t.source == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Many requests can have had the same token. Only the first one that comes
	// back makes the source be asked.
	if t.token == token {
		t.token, t.refused = "", token
	}
	return true
}
