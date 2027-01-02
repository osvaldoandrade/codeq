package ops

import (
	"context"
	"net/http"
	_ "unsafe" // for go:linkname

	hraft "github.com/hashicorp/raft"

	_ "github.com/osvaldoandrade/codeq/internal/leaderforward" // has the functions
	_ "github.com/osvaldoandrade/codeq/internal/raft"          // has the functions
)

// What a Raft group says to a change of its members, and how a node asks another one.

// configurationChange has the fields of hraft.configurationChangeRequest.
type configurationChange struct {
	command hraft.ConfigurationChangeCommand
	id      hraft.ServerID
	address hraft.ServerAddress
	after   uint64
}

//go:linkname nextConfiguration github.com/hashicorp/raft.nextConfiguration
func nextConfiguration(current hraft.Configuration, index uint64, change configurationChange) (hraft.Configuration, error)

//go:linkname notTaken github.com/osvaldoandrade/codeq/internal/raft.notTaken
func notTaken(number int, err error) error

//go:linkname notWritten github.com/osvaldoandrade/codeq/internal/raft.notWritten
func notWritten(cause error) error

//go:linkname errLeaderStays github.com/osvaldoandrade/codeq/internal/raft.errLeaderStays
var errLeaderStays error

//go:linkname newCall github.com/osvaldoandrade/codeq/internal/leaderforward.newCall
func newCall(ctx context.Context, method, url string, in any) (*http.Request, error)

//go:linkname answeredError github.com/osvaldoandrade/codeq/internal/leaderforward.answeredError
func answeredError(addr string, resp *http.Response, body []byte) error
