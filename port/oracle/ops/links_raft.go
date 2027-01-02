package ops

// The codecs of internal/raft. No exported function shows a record of its log: only a
// running group writes one.

import (
	"log/slog"
	_ "unsafe" // for go:linkname

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

// entryID and appliedRecord have the fields of the types with these names there.
type entryID struct{ index, term uint64 }

type appliedRecord struct {
	last            entryID
	opener, through uint64
}

// greetingLayer has the fields of the type with this name there.
type greetingLayer struct {
	hraft.StreamLayer

	format  uint32
	logger  *slog.Logger       //nolint:unused // a part of the layout.
	refused *raft.RefusedPeers //nolint:unused // a part of the layout.
}

// networkTransport has the methods of the type with this name there. Only the type of what it
// holds is asked for.
type networkTransport interface {
	hraft.Transport
	hraft.WithClose
	hraft.WithPreVote
}

// stableStore is the type with this name there. Nobody looks into it here.
type stableStore struct{}

//go:linkname encodeLog github.com/osvaldoandrade/codeq/internal/raft.encodeLog
func encodeLog(log *hraft.Log) ([]byte, error)

//go:linkname decodeLog github.com/osvaldoandrade/codeq/internal/raft.decodeLog
func decodeLog(value []byte, out *hraft.Log) error

//go:linkname logKey github.com/osvaldoandrade/codeq/internal/raft.logKey
func logKey(index uint64) []byte

//go:linkname indexFromKey github.com/osvaldoandrade/codeq/internal/raft.indexFromKey
func indexFromKey(key []byte) (uint64, bool)

//go:linkname stableKey github.com/osvaldoandrade/codeq/internal/raft.stableKey
func stableKey(key []byte) []byte

//go:linkname encodeApplied github.com/osvaldoandrade/codeq/internal/raft.appliedRecord.encode
func encodeApplied(r appliedRecord) []byte

//go:linkname decodeAppliedRecord github.com/osvaldoandrade/codeq/internal/raft.decodeAppliedRecord
func decodeAppliedRecord(value []byte) (appliedRecord, bool)

//go:linkname transportOn github.com/osvaldoandrade/codeq/internal/raft.transportOn
func transportOn(layer hraft.StreamLayer, cfg raft.Config) networkTransport

//go:linkname newStableStore github.com/osvaldoandrade/codeq/internal/raft.newStableStore
func newStableStore(w *walsync.Writer) *stableStore

//go:linkname setStable github.com/osvaldoandrade/codeq/internal/raft.(*stableStore).Set
func setStable(s *stableStore, key, value []byte) error

//go:linkname getStable github.com/osvaldoandrade/codeq/internal/raft.(*stableStore).Get
func getStable(s *stableStore, key []byte) ([]byte, error)

//go:linkname setStableUint64 github.com/osvaldoandrade/codeq/internal/raft.(*stableStore).SetUint64
func setStableUint64(s *stableStore, key []byte, value uint64) error

//go:linkname getStableUint64 github.com/osvaldoandrade/codeq/internal/raft.(*stableStore).GetUint64
func getStableUint64(s *stableStore, key []byte) (uint64, error)

//go:linkname ownGreeting github.com/osvaldoandrade/codeq/internal/raft.(*greetingLayer).own
func ownGreeting(layer *greetingLayer) []byte
