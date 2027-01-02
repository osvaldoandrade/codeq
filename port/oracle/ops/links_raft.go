package ops

// The codecs of internal/raft. No exported function shows a record of its log: only a
// running group writes one.

import (
	"log/slog"
	_ "unsafe" // for go:linkname

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/raft"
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

//go:linkname ownGreeting github.com/osvaldoandrade/codeq/internal/raft.(*greetingLayer).own
func ownGreeting(layer *greetingLayer) []byte
