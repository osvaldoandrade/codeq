//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/auth/jwks"
)

var tokenOps = []Op{{
	Name: "token.validate", In: "issuer audience steps", Out: "outcomes...",
	From: "pkg/auth/jwks.Validator for one token after the other; a step has the token, the time at, and the status and the keys with which the address of the key set answers from then on, a status of 0 being no answer; an outcome is what the server takes from the token, or the refusal and, when the token can be neither accepted nor refused, the time to wait; asked is how often the key set was asked for so far",
	Do:   validated,
}}

type step struct {
	Token  string
	At     time.Time
	Status int
	Keys   string
}

type outcome struct {
	Read       *read  `json:"read,omitempty"`
	Refusal    string `json:"refusal,omitempty"`
	Invalid    bool   `json:"invalid,omitempty"`
	RetryAfter int64  `json:"retryAfterNs,omitempty"`
	Asked      int    `json:"asked"`
}

// issuer is the address of a key set, without a network.
type issuer struct {
	mu    sync.Mutex
	now   step
	asked int
}

// RoundTrip answers with the key set of this step.
func (i *issuer) RoundTrip(r *http.Request) (*http.Response, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.asked++
	if i.now.Status == 0 {
		return nil, errors.New("no answer")
	}
	return &http.Response{StatusCode: i.now.Status, Request: r, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader([]byte(i.now.Keys)))}, nil
}

func validated(in Args) Answer {
	validator, err := jwks.NewValidator(jwks.Config{JwksURL: "https://issuer.example/keys", Issuer: in.Text(0), Audience: in.Text(1)})
	if err != nil {
		return refused(err)
	}
	keys := new(issuer)
	inside[*http.Client](validator, "client").Transport = keys
	var outcomes []any
	for _, s := range decoded[[]step](in, 2) {
		keys.mu.Lock()
		keys.now = s
		keys.mu.Unlock()
		*insideOf[func() time.Time](validator, "now") = func() time.Time { return s.At }
		claims, err := validator.Validate(s.Token)
		waitForKeys(validator)
		outcomes = append(outcomes, encoded(told(claims, err, keys.asked)))
	}
	return ok(outcomes...)
}

func told(c *auth.Claims, err error, asked int) outcome {
	if err == nil {
		return outcome{Read: &read{c.Subject, c.Email, c.Issuer, c.Audience, c.Scopes, moment(c.ExpiresAt), moment(c.IssuedAt), c.EventTypes}, Asked: asked}
	}
	wait, _ := auth.RetryAfter(err)
	return outcome{Refusal: err.Error(), Invalid: errors.Is(err, auth.ErrInvalidToken), RetryAfter: int64(wait), Asked: asked}
}

// waitForKeys waits for a key set that was asked for without waiting for it, so the next step
// does not run ahead of it.
func waitForKeys(validator auth.Validator) {
	mu := insideOf[sync.Mutex](validator, "mu")
	for {
		mu.Lock()
		waits := !reflect.ValueOf(validator).Elem().FieldByName("inflight").IsNil()
		mu.Unlock()
		if !waits {
			return
		}
		time.Sleep(50 * time.Microsecond)
	}
}

// insideOf returns the place of an unexported field. It is found by its name, and another type
// is a panic, so a change there cannot go unseen.
func insideOf[T any](owner any, name string) *T {
	field := reflect.ValueOf(owner).Elem().FieldByName(name)
	if !field.IsValid() || field.Type() != reflect.TypeFor[T]() {
		panic(badQuestion(fmt.Sprintf("%T has no field %s of the type %s", owner, name, reflect.TypeFor[T]())))
	}
	return (*T)(field.Addr().UnsafePointer())
}

func inside[T any](owner any, name string) T { return *insideOf[T](owner, name) }
