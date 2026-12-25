package ratelimit

import (
	"context"
	"sync"
)

// lines are where requests wait for a token, one line for each bucket that has
// waiting requests. The zero value has none.
type lines struct {
	mu   sync.Mutex
	open map[bucketKey]*line
}

// line gives the turn to one request after the other, in the order they came.
type line struct {
	// turn has room for one value. Whoever put it there has the turn.
	turn chan struct{}
	// length counts the requests in the line, also the one that has the turn.
	length int
}

// isOpen reports whether requests wait for a token of the bucket.
func (l *lines) isOpen(key bucketKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.open[key] != nil
}

// enter joins the line of the bucket and waits for the turn. The caller gives it
// up with leave. enter returns the error of ctx when ctx ends before the turn
// comes.
func (l *lines) enter(ctx context.Context, key bucketKey) (leave func(), err error) {
	in := l.join(key)
	select {
	case in.turn <- struct{}{}:
		return func() {
			<-in.turn
			l.quit(key, in)
		}, nil
	case <-ctx.Done():
		l.quit(key, in)
		return nil, ctx.Err()
	}
}

func (l *lines) join(key bucketKey) *line {
	l.mu.Lock()
	defer l.mu.Unlock()
	in := l.open[key]
	if in == nil {
		in = &line{turn: make(chan struct{}, 1)}
		if l.open == nil {
			l.open = make(map[bucketKey]*line)
		}
		l.open[key] = in
	}
	in.length++
	return in
}

func (l *lines) quit(key bucketKey, in *line) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if in.length--; in.length == 0 {
		delete(l.open, key)
	}
}
