package pebble

import (
	"context"
	"strconv"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/repository"
)

// Outboxes are the outboxes of all shards, in their order. An administrator sees
// them as one.
type Outboxes []*Outbox

// List is Outbox.List over the shards, one after the other.
func (o Outboxes) List(ctx context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
	deliveries, next, err := repository.AcrossPartitions(ctx, shardNames(len(o)), limit, cursor, func(ctx context.Context, shard string, limit int, cursor string) ([]callback.Delivery, string, error) {
		i, _ := strconv.Atoi(shard) // one of shardNames
		page, err := o[i].List(ctx, tenantID, state, limit, cursor)
		if err != nil {
			return nil, "", err
		}
		return page.Deliveries, page.NextCursor, nil
	})
	if err != nil {
		return nil, err
	}
	return &callback.Page{Deliveries: deliveries, NextCursor: next}, nil
}

// Redeliver is Outbox.Redeliver on the shard that has the task of the event.
func (o Outboxes) Redeliver(ctx context.Context, tenantID, eventID string) error {
	taskID, ok := callback.TaskOf(eventID)
	if !ok {
		return ErrNoCallback
	}
	return o[shardOf(taskID, len(o))].Redeliver(ctx, tenantID, eventID)
}
