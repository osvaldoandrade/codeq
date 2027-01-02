//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"errors"
	"strconv"

	"github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"
)

var raftOps = []Op{
	{
		Name: "raft.write_log", In: "index term type data extensions appended_at", Out: "record", From: "internal/raft.encodeLog",
		Do: func(in Args) Answer {
			return result(encodeLog(&hraft.Log{Index: in.Uint64(0), Term: in.Uint64(1), Type: number(in, 2, logType), Data: in.Bytes(3), Extensions: in.Bytes(4), AppendedAt: in.Time(5)}))
		},
	},
	{
		Name: "raft.read_log", In: "record", Out: "index term type data extensions appended_at", From: "internal/raft.decodeLog",
		Do: func(in Args) Answer {
			var log hraft.Log
			if err := decodeLog(in.Bytes(0), &log); err != nil {
				return refused(err)
			}
			return ok(log.Index, log.Term, uint8(log.Type), log.Data, log.Extensions, log.AppendedAt.UTC())
		},
	},
	{
		Name: "raft.log_key", In: "index", Out: "key", From: "internal/raft.logKey",
		Do: func(in Args) Answer { return ok(logKey(in.Uint64(0))) },
	},
	{
		Name: "raft.read_log_key", In: "key", Out: "index is_one", From: "internal/raft.indexFromKey",
		Do: func(in Args) Answer {
			index, known := indexFromKey(in.Bytes(0))
			return ok(index, known)
		},
	},
	{
		Name: "raft.stable_key", In: "name", Out: "key", From: "internal/raft.stableKey",
		Do: func(in Args) Answer { return ok(stableKey(in.Bytes(0))) },
	},
	{
		Name: "raft.write_applied", In: "index term opener through", Out: "record", From: "internal/raft.appliedRecord.encode",
		Do: func(in Args) Answer {
			return ok(encodeApplied(appliedRecord{entryID{in.Uint64(0), in.Uint64(1)}, in.Uint64(2), in.Uint64(3)}))
		},
	},
	{
		Name: "raft.read_applied", In: "record", Out: "index term opener through counts", From: "internal/raft.decodeAppliedRecord",
		Do: func(in Args) Answer {
			record, counts := decodeAppliedRecord(in.Bytes(0))
			return ok(record.last.index, record.last.term, record.opener, record.through, counts)
		},
	},
	{
		Name: "raft.greeting", In: "format", Out: "greeting", From: "internal/raft.(*greetingLayer).own",
		Do: func(in Args) Answer { return ok(ownGreeting(&greetingLayer{format: number(in, 0, format)})) },
	},
	{
		Name: "raft.write_batch", In: "writes", Out: "data", From: "github.com/cockroachdb/pebble.Batch.Repr, which is the data of a log entry; writes are [what, key, value] with what one of set, delete, and delete_range, whose value is the end",
		Do: writeBatch,
	},
	{
		Name: "raft.read_batch", In: "data", Out: "writes sequence", From: "github.com/cockroachdb/pebble.ReadBatch and its BatchReader",
		Do: readBatch,
	},
}

// write is a change in a batch. Its key and its value are in base64.
type write struct {
	What  string `json:"what"`
	Key   []byte `json:"key"`
	Value []byte `json:"value,omitempty"`
}

func writeBatch(in Args) Answer {
	var batch pebble.Batch
	defer func() { _ = batch.Close() }()
	for _, w := range decoded[[]write](in, 0) {
		var err error
		switch w.What {
		case "set":
			err = batch.Set(w.Key, w.Value, nil)
		case "delete":
			err = batch.Delete(w.Key, nil)
		case "delete_range":
			err = batch.DeleteRange(w.Key, w.Value, nil)
		default:
			err = errors.New("no change " + w.What)
		}
		if err != nil {
			panic(badQuestion(err.Error()))
		}
	}
	return ok(batch.Repr())
}

func readBatch(in Args) Answer {
	var batch pebble.Batch
	defer func() { _ = batch.Close() }()
	if err := batch.SetRepr(in.Bytes(0)); err != nil {
		return refused(err)
	}
	names := map[pebble.InternalKeyKind]string{pebble.InternalKeyKindSet: "set", pebble.InternalKeyKindDelete: "delete", pebble.InternalKeyKindRangeDelete: "delete_range"}
	writes := []write{}
	for reader := batch.Reader(); ; {
		kind, key, value, more, err := reader.Next()
		if err != nil {
			return refused(err)
		}
		if !more {
			return ok(encoded(writes), batch.Count())
		}
		writes = append(writes, write{names[kind], key, value})
	}
}

func logType(text string) (hraft.LogType, error) {
	n, err := strconv.ParseUint(text, 10, 8)
	return hraft.LogType(n), err
}

func format(text string) (uint32, error) {
	n, err := strconv.ParseUint(text, 10, 32)
	return uint32(n), err
}
