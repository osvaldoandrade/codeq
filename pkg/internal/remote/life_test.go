package remote

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type key struct{}

func TestALife(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLife()
		caller, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "value"))
		one, over, err := l.Begin(caller)
		if err != nil || one.Value(key{}) != "value" {
			t.Fatalf("the context of the call has the value %v (%v)", one.Value(key{}), err)
		}
		cancel()
		if err := Ended(one); !errors.Is(err, context.Canceled) || errors.Is(err, ErrClosed) {
			t.Errorf("the call was ended by its caller with %v", err)
		}
		over()

		two, over, err := l.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-two.Done()
			time.Sleep(time.Second) // the call has something to finish
			over()
		}()
		began := time.Now()
		l.End()
		if err := Ended(two); !errors.Is(err, ErrClosed) || errors.Is(err, context.Canceled) {
			t.Errorf("the call was ended with the client with %v", err)
		}
		if took := time.Since(began); took != time.Second {
			t.Errorf("the client was closed after %v, before the call was over", took)
		}
		if _, _, err := l.Begin(t.Context()); !errors.Is(err, ErrClosed) {
			t.Errorf("a client that is closed takes a call: %v", err)
		}
		if err := l.Context().Err(); err == nil {
			t.Error("the life goes on")
		}
		l.End()
	})
}
