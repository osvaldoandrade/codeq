//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/hashicorp/go-hclog"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	store "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

const stores = "internal/storage/datadir."

// The operations of this file let the server write into a store in memory, and say what is in it
// afterwards: every key and its value.
var storeOps = []Op{
	{
		Name: "local.marker", In: "shards index created_by cluster", Out: "keys_and_values...", From: stores + "Directory.Claim for a new store, " + stores + "SetCluster when there is a cluster",
		Do: markStore,
	},
	{
		Name: "local.joining", In: "was empty join", Out: "joins keys_and_values...", From: stores + "Joining; was says whether the mark was there",
		Do: joinStore,
	},
	{
		Name: "local.recovery", In: "recovery", Out: "keys_and_values...", From: stores + "PlanRecovery",
		Do: func(in Args) Answer {
			return inStore(func(db *pebble.DB) error { return datadir.PlanRecovery(db, decoded[membership.Recovery](in, 0)) })
		},
	},
	{
		Name: "local.history", In: "recovery history", Out: "keys_and_values...", From: stores + "PlanRecovery, and then " + stores + "BeginRecovery",
		Do: func(in Args) Answer {
			return inStore(func(db *pebble.DB) error {
				return errors.Join(datadir.PlanRecovery(db, decoded[membership.Recovery](in, 0)), datadir.BeginRecovery(db, decoded[membership.History](in, 1)))
			})
		},
	},
	{
		Name: "local.holds_tasks", In: "keys...", Out: "holds", From: stores + "HoldsTasks for a store with these keys",
		Do: func(in Args) Answer {
			db := emptyStore()
			defer func() { _ = db.Close() }()
			for i := range in {
				if err := db.Set(in.Bytes(i), nil, nil); err != nil {
					return refused(err)
				}
			}
			return result(datadir.HoldsTasks(db))
		},
	},
	{
		Name: "raft.vote", In: "term id address", Out: "keys_and_values...", From: "the stable store of internal/raft under a node of github.com/hashicorp/raft, after the request of a member for a vote",
		Do: voted,
	},
	{
		Name: "raft.read_stable", In: "value", Out: "number", From: "internal/raft.stableStore.GetUint64",
		Do: func(in Args) Answer {
			db := emptyStore()
			defer func() { _ = db.Close() }()
			stable := stableOf{newStableStore(walsync.NewWriter(db, false))}
			if err := stable.Set([]byte("CurrentTerm"), in.Bytes(0)); err != nil {
				return refused(err)
			}
			return result(stable.GetUint64([]byte("CurrentTerm")))
		},
	},
	{
		Name: "count.read", In: "value", Out: "count", From: adapter + "DB.absoluteCount, for what codeq/absolute-count holds",
		Do: func(in Args) Answer {
			return counted(in.Bytes(0), func(db *store.DB) Answer { return result(absoluteCount(db)) })
		},
	},
	{
		Name: "count.add", In: "before added", Out: "key value", From: adapter + "DB.stageAbsoluteReservation, for a store that has room for 1000",
		Do: func(in Args) Answer {
			return counted(nil, func(db *store.DB) Answer {
				var batch pebble.Batch
				defer func() { _ = batch.Close() }()
				if err := stageAbsoluteReservation(db, &batch, in.Int64(0), in.Int64(1)); err != nil {
					return refused(err)
				}
				var written []any
				for reader := batch.Reader(); ; {
					_, key, value, more, err := reader.Next()
					if err != nil || !more {
						return ok(written...)
					}
					written = append(written, key, value)
				}
			})
		},
	},
	{
		Name: "raft.write_configuration", In: "servers", Out: "data", From: "github.com/hashicorp/raft.EncodeConfiguration, which is the data of an entry with the members; the suffrage is 0 for a voter and 1 for a learner",
		Do: func(in Args) Answer {
			return ok(hraft.EncodeConfiguration(hraft.Configuration{Servers: decoded[[]hraft.Server](in, 0)}))
		},
	},
	{
		Name: "raft.read_configuration", In: "data", Out: "servers", From: "github.com/hashicorp/raft.DecodeConfiguration",
		Do: func(in Args) Answer { return ok(encoded(hraft.DecodeConfiguration(in.Bytes(0)).Servers)) },
	},
	{
		Name: "raft.write_snapshot", In: "index term servers configuration_index state", Out: "files_and_contents...", From: "github.com/hashicorp/raft.FileSnapshotStore; the time of the snapshot, which is the third number of its name, is 1792411200000 here",
		Do: writeSnapshot,
	},
	{
		Name: "raft.read_snapshot", In: "metadata state", Out: "metadata state", From: "github.com/hashicorp/raft.FileSnapshotStore, for the directory 3-7-1792411200000",
		Do: readSnapshot,
	},
}

func emptyStore() *pebble.DB {
	db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem(), FormatMajorVersion: datadir.PebbleFormat})
	if err != nil {
		panic(err)
	}
	return db
}

// contents are the keys of a store in order, each one with its value.
func contents(db *pebble.DB) []any {
	var all []any
	each, err := db.NewIter(nil)
	if err != nil {
		panic(err)
	}
	defer func() { _ = each.Close() }()
	for each.First(); each.Valid(); each.Next() {
		all = append(all, strings.Clone(string(each.Key())), strings.Clone(string(each.Value())))
	}
	return all
}

func inStore(change func(*pebble.DB) error) Answer {
	db := emptyStore()
	defer func() { _ = db.Close() }()
	if err := change(db); err != nil {
		return refused(err)
	}
	return ok(contents(db)...)
}

// inFolder gives the server a directory of its own.
func inFolder(use func(path string) Answer) Answer {
	path, err := os.MkdirTemp("", "codeq-oracle-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(path) }()
	return use(path)
}

func markStore(in Args) Answer {
	return inFolder(func(path string) Answer {
		directory, err := datadir.Open(path, in.Int(0), in.Text(2))
		if err != nil {
			return refused(err)
		}
		return inStore(func(db *pebble.DB) error {
			if _, err := directory.Claim(in.Int(1), db); err != nil || in.Text(3) == "" {
				return err
			}
			return datadir.SetCluster(db, in.Text(3))
		})
	})
}

func joinStore(in Args) Answer {
	db := emptyStore()
	defer func() { _ = db.Close() }()
	if in.Bool(0) {
		if _, err := datadir.Joining(db, true, true); err != nil {
			return refused(err)
		}
	}
	joins, err := datadir.Joining(db, in.Bool(1), in.Bool(2))
	if err != nil {
		return refused(err)
	}
	return ok(append([]any{joins}, contents(db)...)...)
}

// counted opens a whole store of the server, with this count in it.
func counted(value []byte, use func(*store.DB) Answer) Answer {
	return inFolder(func(path string) Answer {
		db, err := store.Open(store.Options{Path: path, FsyncOnCommit: true})
		if err != nil {
			panic(err)
		}
		defer func() { _ = db.Close() }()
		if err := db.SetAbsoluteExpiryCapacity(1000, "0"); err != nil {
			panic(err)
		}
		if value != nil {
			if err := db.Set([]byte("codeq/absolute-count"), value); err != nil {
				panic(err)
			}
		}
		return use(db)
	})
}

// stableOf lets the library use the stable store of the server.
type stableOf struct{ store *stableStore }

// Set stores bytes.
func (s stableOf) Set(key, value []byte) error { return setStable(s.store, key, value) }

// Get returns bytes.
func (s stableOf) Get(key []byte) ([]byte, error) { return getStable(s.store, key) }

// SetUint64 stores a number.
func (s stableOf) SetUint64(key []byte, value uint64) error {
	return setStableUint64(s.store, key, value)
}

// GetUint64 returns a number.
func (s stableOf) GetUint64(key []byte) (uint64, error) { return getStableUint64(s.store, key) }

// nothing is a state machine that holds nothing.
type nothing struct{ hraft.FSM }

// voted asks a node that knows no other one, and therefore never wants to lead.
func voted(in Args) Answer {
	request := number(Args{[]byte("request_vote")}, 0, kindOf)
	ask, _ := request.request.(*hraft.RequestVoteRequest)
	*ask = hraft.RequestVoteRequest{RPCHeader: hraft.RPCHeader{ProtocolVersion: hraft.ProtocolVersionMax, ID: in.Bytes(1), Addr: in.Bytes(2)}, Term: in.Uint64(0)}
	asked := newLine(request.sent(nil))
	transport := onLine(nil, asked)
	return inStore(func(db *pebble.DB) error {
		conf := hraft.DefaultConfig()
		conf.LocalID, conf.Logger = "a", hclog.NewNullLogger()
		node, err := hraft.NewRaft(conf, nothing{}, hraft.NewInmemStore(), stableOf{newStableStore(walsync.NewWriter(db, false))}, hraft.NewInmemSnapshotStore(), transport)
		if err != nil {
			return err
		}
		select {
		case <-asked.closed:
		case <-time.After(time.Minute):
			err = errors.New("no answer to the request for a vote")
		}
		return errors.Join(err, node.Shutdown().Error(), transport.Close())
	})
}

// takenAt is the time in the name of a snapshot. The library takes that of the machine.
const takenAt = "1792411200000"

var timeOfSnapshot = regexp.MustCompile(`(\d+-\d+)-\d{13}`)

func writeSnapshot(in Args) Answer {
	return inFolder(func(path string) Answer {
		snapshots, err := hraft.NewFileSnapshotStoreWithLogger(path, 1, hclog.NewNullLogger())
		if err != nil {
			panic(err)
		}
		transport := onLine(nil, nil)
		defer func() { _ = transport.Close() }()
		sink, err := snapshots.Create(hraft.SnapshotVersionMax, in.Uint64(0), in.Uint64(1), hraft.Configuration{Servers: decoded[[]hraft.Server](in, 2)}, in.Uint64(3), transport)
		if err != nil {
			return refused(err)
		}
		_, err = sink.Write(in.Bytes(4))
		if err := errors.Join(err, sink.Close()); err != nil {
			return refused(err)
		}
		return ok(files(path)...)
	})
}

// files are the names and the contents of the files below a directory.
func files(path string) []any {
	var all []any
	err := filepath.Walk(path, func(file string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		content, err := os.ReadFile(file) // #nosec G304 G122 -- it is a file that the library has just written.
		name, _ := filepath.Rel(path, file)
		all = append(all, timeOfSnapshot.ReplaceAllString(filepath.ToSlash(name), "$1-"+takenAt), timeOfSnapshot.ReplaceAll(content, []byte("$1-"+takenAt)))
		return err
	})
	if err != nil {
		panic(err)
	}
	return all
}

func readSnapshot(in Args) Answer {
	return inFolder(func(path string) Answer {
		snapshots, err := hraft.NewFileSnapshotStoreWithLogger(path, 1, hclog.NewNullLogger())
		if err != nil {
			panic(err)
		}
		folder := filepath.Join(path, "snapshots", "3-7-"+takenAt)
		if err := errors.Join(os.MkdirAll(folder, 0o700), os.WriteFile(filepath.Join(folder, "meta.json"), in.Bytes(0), 0o600), os.WriteFile(filepath.Join(folder, "state.bin"), in.Bytes(1), 0o600)); err != nil {
			panic(err)
		}
		found, err := snapshots.List()
		if err != nil {
			return refused(err)
		}
		if len(found) == 0 {
			return refused(errors.New("there is no snapshot"))
		}
		meta, reader, err := snapshots.Open(found[0].ID)
		if err != nil {
			return refused(errors.New(strings.ReplaceAll(err.Error(), path, "")))
		}
		defer func() { _ = reader.Close() }()
		state := make([]byte, meta.Size)
		n, _ := reader.Read(state)
		text, err := json.Marshal(meta)
		if err != nil {
			return refused(err)
		}
		return ok(text, state[:n])
	})
}
