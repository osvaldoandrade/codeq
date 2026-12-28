package membership

import (
	"context"
	"errors"
	"log/slog"
	"time"

	core "github.com/osvaldoandrade/codeq/internal/core/membership"
)

const (
	// readyWithin bounds how long a node may take to say that it takes requests, and
	// readyPoll separates two questions.
	readyWithin = time.Second
	readyPoll   = 50 * time.Millisecond
)

// The events that a handover writes to the log.
const (
	eventHandedOver     = "codeq_shard_handed_over"
	eventHandoverFailed = "codeq_shard_handover_failed"
)

// What becomes of a handover.
const (
	// HandedOver is a group that the other node leads now.
	HandedOver = "moved"
	// HandoverFailed is a group that has stopped its writes for the other node, for
	// an election timeout at most, and that the other node does not lead.
	HandoverFailed = "failed"
	// HandoverWaits is a group that stays, because the other node could not take it
	// now. Nothing was tried.
	HandoverWaits = "waits"
)

// Handover gives the leadership of a group that this node leads to another one.
type Handover struct {
	Groups Groups
	// Ready returns why a node takes no requests now, or nil when it does.
	Ready func(ctx context.Context, node string) error
	// Count is told what became of each handover.
	Count  func(group int, reason, outcome string)
	Logger *slog.Logger
}

// UnfitError reports a node that cannot take a group over now. The group has not
// noticed anything.
type UnfitError struct {
	Cause error
}

func (e *UnfitError) Error() string { return e.Cause.Error() }

// Unwrap returns what the node lacks.
func (e *UnfitError) Unwrap() error { return e.Cause }

// Give hands a group over to a node and returns nil once that one leads it. After an
// UnfitError nothing was tried. Any other error is a transfer that has not arrived,
// and the group took no writes for an election timeout at most. reason says in the
// metric and in the log what the handover is for.
func (h Handover) Give(ctx context.Context, group int, node, reason string) error {
	began := time.Now()
	err := h.give(ctx, group, node)
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		return err // the caller has given up, and that says nothing about the node
	}
	about := []any{"shard", group, "to", node, "reason", reason}
	var unfit *UnfitError
	switch {
	case err == nil:
		h.Count(group, reason, HandedOver)
		h.Logger.InfoContext(ctx, "this node has handed a shard to another one", append(about, "event", eventHandedOver, "tookMs", time.Since(began).Milliseconds())...)
	case errors.As(err, &unfit):
		// The caller knows whether it asks again and again. So it says this.
		h.Count(group, reason, HandoverWaits)
	default:
		h.Count(group, reason, HandoverFailed)
		h.Logger.WarnContext(ctx, "a shard has not arrived at the node it was handed to", append(about, "event", eventHandoverFailed, "err", err)...)
	}
	return err
}

// give looks before it transfers, because a transfer to a node that cannot take the
// group stops the writes for nothing. The node votes in the group, it has the entry
// that this node has just written, and it says itself that it takes requests. That
// leaves out one that waits to be added, one that is behind and one that shuts down.
func (h Handover) give(ctx context.Context, group int, node string) error {
	g, err := h.Groups.Take(ctx, group, core.Step{Action: core.Fence, For: core.Transfer, ID: node})
	if err == nil {
		err = g.CheckTarget(node)
	}
	if err == nil {
		err = h.awaitReady(ctx, node)
	}
	if err != nil {
		return &UnfitError{Cause: err}
	}
	_, err = h.Groups.Take(ctx, group, core.Step{Action: core.Transfer, ID: node})
	return err
}

// awaitReady asks the node until it takes requests, for readyWithin at most. While a
// node takes over another group it knows no leader of that one, and is not ready for
// a moment.
func (h Handover) awaitReady(ctx context.Context, node string) error {
	ctx, cancel := context.WithTimeout(ctx, readyWithin)
	defer cancel()
	for {
		err := h.Ready(ctx, node)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(readyPoll):
		}
	}
}
