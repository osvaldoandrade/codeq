package repository

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// PartitionLister lists one page of a task listing within a single partition
// (a shard), resuming after cursor when it is not empty.
type PartitionLister func(ctx context.Context, partition string, limit int, cursor string) (*domain.TaskPage, error)

// ListAcrossPartitions is AcrossPartitions for a listing of tasks.
func ListAcrossPartitions(ctx context.Context, partitions []string, limit int, cursor string, list PartitionLister) (*domain.TaskPage, error) {
	tasks, next, err := AcrossPartitions(ctx, partitions, limit, cursor, func(ctx context.Context, partition string, limit int, cursor string) ([]*domain.Task, string, error) {
		page, err := list(ctx, partition, limit, cursor)
		if err != nil {
			return nil, "", err
		}
		return page.Tasks, page.NextCursor, nil
	})
	if err != nil {
		return nil, err
	}
	return &domain.TaskPage{Tasks: tasks, NextCursor: next}, nil
}

// partitionCursor is the opaque cursor of a listing that spans partitions:
// the partition to resume in and that partition's own cursor.
type partitionCursor struct {
	Partition string `json:"p"`
	Cursor    string `json:"c,omitempty"`
}

// AcrossPartitions returns up to limit items of a listing that spans
// partitions, visiting them in the given order and each one from its own
// cursor. list returns one page of a partition and the cursor behind it, which
// is empty on the last page. The returned cursor names the partition to resume
// in, so it stays valid while the set of partitions is unchanged; a cursor
// naming an unknown partition fails with domain.ErrInvalidCursor. Any partition
// error fails the whole page: a listing never skips a partition silently.
func AcrossPartitions[T any](ctx context.Context, partitions []string, limit int, cursor string, list func(ctx context.Context, partition string, limit int, cursor string) (items []T, next string, err error)) (items []T, next string, err error) {
	start, inner, err := decodePartitionCursor(partitions, cursor)
	if err != nil {
		return nil, "", err
	}
	items = []T{}
	for i := start; i < len(partitions) && len(items) < limit; i++ {
		page, more, err := list(ctx, partitions[i], limit-len(items), inner)
		if err != nil {
			return nil, "", err
		}
		inner = ""
		items = append(items, page...)
		if more != "" {
			return items, encodePartitionCursor(partitions[i], more), nil
		}
		if len(items) >= limit && i+1 < len(partitions) {
			next = encodePartitionCursor(partitions[i+1], "")
		}
	}
	return items, next, nil
}

func encodePartitionCursor(partition, cursor string) string {
	b, _ := json.Marshal(partitionCursor{Partition: partition, Cursor: cursor})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodePartitionCursor(partitions []string, cursor string) (int, string, error) {
	if cursor == "" {
		return 0, "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, "", domain.ErrInvalidCursor
	}
	var pc partitionCursor
	if err := json.Unmarshal(raw, &pc); err != nil {
		return 0, "", domain.ErrInvalidCursor
	}
	for i, p := range partitions {
		if p == pc.Partition {
			return i, pc.Cursor, nil
		}
	}
	return 0, "", domain.ErrInvalidCursor
}
