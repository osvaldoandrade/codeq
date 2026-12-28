package remote

import (
	"context"
	"sync"
)

// Life is the time in which a client takes calls: until it is closed.
type Life struct {
	ctx context.Context
	end context.CancelCauseFunc

	mu    sync.Mutex
	over  bool
	calls sync.WaitGroup
}

// NewLife returns a life that has begun.
func NewLife() *Life {
	l := &Life{}
	l.ctx, l.end = context.WithCancelCause(context.Background())
	return l
}

// Context returns the context that ends with the life, because of ErrClosed.
func (l *Life) Context() context.Context { return l.ctx }

// Begin returns the context for a call. It ends with that of the caller, and because of
// ErrClosed when the client is closed. The call says with returned that it is over. The
// error is ErrClosed for a client that is closed already.
func (l *Life) Begin(caller context.Context) (ctx context.Context, returned func(), err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		return nil, nil, ErrClosed
	}
	l.calls.Add(1)
	ctx, cancel := context.WithCancelCause(caller)
	stop := context.AfterFunc(l.ctx, func() { cancel(ErrClosed) })
	return ctx, func() {
		stop()
		cancel(nil)
		l.calls.Done()
	}, nil
}

// End ends the calls and returns once they are over. Calling it again does nothing.
func (l *Life) End() {
	l.mu.Lock()
	l.over = true
	l.mu.Unlock()
	l.end(ErrClosed)
	l.calls.Wait()
}
