//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"context"
	"encoding/base64"
	"strconv"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var cursorOps = []Op{
	{
		Name: "cursor.tasks", In: "command tenant state cursor", Out: "range from", From: adapter + "stateRanges, " + adapter + "resumePoint",
		Do: func(in Args) Answer {
			ranges, err := stateRanges(in.command(0), in.Text(1), domain.QueueState(in.Text(2)))
			if err != nil {
				return refused(err)
			}
			i, from, err := resumePoint(ranges, in.Text(3))
			if err != nil {
				return refused(err)
			}
			return ok(i, from)
		},
	},
	{
		Name: "cursor.of_key", In: "key", Out: "cursor", From: "the cursor of a listing of tasks, schedules, topics and subscriptions",
		Do: func(in Args) Answer { return ok(base64.RawURLEncoding.EncodeToString(in.Bytes(0))) },
	},
	{
		Name: "cursor.of_queue", In: "command tenant", Out: "cursor", From: adapter + "queueRef.cursor",
		Do: func(in Args) Answer { return ok(queueCursor(refOf(in.command(0), in.Text(1)))) },
	},
	{
		Name: "cursor.queues", In: "tenant all_tenants cursor", Out: "command tenant", From: adapter + "queueOfCursor",
		Do: func(in Args) Answer {
			ref, err := queueOfCursor(domain.QueueQuery{TenantID: in.Text(0), AllTenants: in.Bool(1), Cursor: in.Text(2)})
			if err != nil {
				return refused(err)
			}
			return ok(string(ref.cmd), ref.tenant)
		},
	},
	{
		Name: "cursor.audit", In: "since until cursor", Out: "lower upper", From: adapter + "auditSpanOf",
		Do: func(in Args) Answer {
			query := audit.Query{Cursor: in.Text(2)}
			if in.Text(0) != "" {
				query.Since = in.Time(0)
			}
			if in.Text(1) != "" {
				query.Until = in.Time(1)
			}
			span, err := auditSpanOf(query)
			if err != nil {
				return refused(err)
			}
			return ok(span.lower, span.upper)
		},
	},
	{
		Name: "cursor.shards", In: "shards limit cursor", Out: "items next", From: "internal/repository.AcrossPartitions over the shards of a server; shards lists how many items each one has, an item is its shard and its number in it, and the number behind a page is the cursor of a shard",
		Do: acrossShards,
	},
}

func acrossShards(in Args) Answer {
	shards := decoded[[]int](in, 0)
	items, next, err := repository.AcrossPartitions(context.Background(), shardNames(len(shards)), in.Int(1), in.Text(2), func(_ context.Context, shard string, limit int, cursor string) (items []string, next string, err error) {
		index, err := strconv.Atoi(shard)
		if err != nil {
			return nil, "", err
		}
		first := 0
		if cursor != "" {
			if first, err = strconv.Atoi(cursor); err != nil {
				return nil, "", domain.ErrInvalidCursor
			}
		}
		for i := first; i < shards[index] && len(items) < limit; i++ {
			items = append(items, shard+"/"+strconv.Itoa(i))
		}
		if first+len(items) < shards[index] {
			next = strconv.Itoa(first + len(items))
		}
		return items, next, nil
	})
	if err != nil {
		return refused(err)
	}
	return ok(encoded(items), next)
}
