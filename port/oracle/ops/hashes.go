//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
)

var hashOps = []Op{
	{
		Name: "hash.shard", In: "key shards", Out: "shard", From: adapter + "shardOf",
		Do: func(in Args) Answer { return ok(shardOf(in.Text(0), in.Int(1))) },
	},
	{
		Name: "hash.shard_of_concurrency_key", In: "command tenant concurrency_key shards", Out: "shard", From: adapter + "ShardedTaskRepository.shardOfKey",
		Do: func(in Args) Answer {
			shards := in.Int(3)
			if shards < 1 || shards > 1<<16 {
				panic(badQuestion("the number of shards"))
			}
			return ok(shardOfKey(&shardedTasks{shards: make([]*pebble.TaskRepository, shards)}, in.command(0), in.Text(1), in.Text(2)))
		},
	},
	{
		Name: "hash.content", In: "command payload", Out: "sha256", From: adapter + "taskContentHash",
		Do: func(in Args) Answer { return ok(taskContentHash(in.command(0), in.Text(1))) },
	},
	{
		Name: "hash.destination", In: "webhook", Out: "destination", From: "internal/core/callback.Destination",
		Do: func(in Args) Answer { return ok(callback.Destination(in.Text(0))) },
	},
	{
		Name: "hash.signature", In: "secret at body", Out: "timestamp signature", From: "internal/core/callback.Sign",
		Do: func(in Args) Answer {
			timestamp, signature := callback.Sign(in.Text(0), in.Time(1), in.Bytes(2))
			return ok(timestamp, signature)
		},
	},
	{
		Name: "hash.topic_id", In: "tenant topic", Out: "id", From: "internal/core/queuetopic.PhysicalID",
		Do: func(in Args) Answer { return ok(queuetopic.PhysicalID(in.Text(0), in.Text(1))) },
	},
	{
		Name: "hash.schedule_id", In: "tenant name", Out: "id", From: "internal/core/schedule.PhysicalID",
		Do: func(in Args) Answer { return ok(schedule.PhysicalID(in.Text(0), in.Text(1))) },
	},
}

var idempotencyOps = []Op{
	{
		Name: "idempotency.valid", In: "key", Out: "valid", From: "internal/core/task.ValidIdempotencyKey",
		Do: func(in Args) Answer { return ok(coretask.ValidIdempotencyKey(in.Text(0))) },
	},
	{
		Name: "idempotency.tenant", In: "tenant key", Out: "stored", From: "internal/core/task.TenantIdempotencyKey, which internal/server/http/tasks.storageIdempotencyKey takes for a token without a binding",
		Do: func(in Args) Answer { return ok(coretask.TenantIdempotencyKey(in.Text(0), in.Text(1))) },
	},
	{
		Name: "idempotency.binding", In: "tenant event_type key", Out: "stored", From: "internal/core/task.BindingIdempotencyKey, which internal/server/http/tasks.storageIdempotencyKey takes for a binding",
		Do: func(in Args) Answer { return ok(coretask.BindingIdempotencyKey(in.Text(0), in.Text(1), in.Text(2))) },
	},
	{
		Name: "idempotency.keyed", In: "command concurrency_key stored", Out: "stored", From: "internal/core/task.KeyedIdempotencyKey",
		Do: func(in Args) Answer { return ok(coretask.KeyedIdempotencyKey(in.command(0), in.Text(1), in.Text(2))) },
	},
	{
		Name: "idempotency.slot", In: "schedule_id slot", Out: "key", From: "internal/core/schedule.SlotKey",
		Do: func(in Args) Answer { return ok(schedule.SlotKey(in.Text(0), in.Time(1))) },
	},
	{
		Name: "idempotency.read_slot", In: "key", Out: "schedule_id slot", From: "internal/core/schedule.SlotOf",
		Do: func(in Args) Answer {
			id, slot, known := schedule.SlotOf(in.Text(0))
			if !known {
				return ok()
			}
			return ok(id, slot)
		},
	},
}
