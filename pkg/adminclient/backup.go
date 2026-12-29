package adminclient

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A backup is a tar archive. Its first entry has the version of the format. The state of
// each shard follows in parts, and then a manifest with the length and the SHA-256 of
// each state. The package internal/archive describes it.
const (
	formatEntry   = "codeq-backup"
	manifestEntry = "manifest.json"
	knownFormat   = "1"
	// tarEnd is how many zero bytes end an archive.
	tarEnd = 1024
)

// Backup writes a backup of the whole server to w, while the server goes on, and checks
// it on the way. After an error, what w has got is no backup.
//
// The backup holds the payloads and the results of every tenant: keep it like the data
// directory. docs/recovery.md of the server says how to start a server from it.
//
// The node that leads all shards writes it. While several nodes lead them, the error is a
// LeadershipSplitError: TransferLeadership brings the shards together.
//
// A server that sends nothing for 90 seconds is given up. As long as w has got nothing, the
// client then asks the next address or, when there is only one, that one once more. Later
// the error is final. A deadline of ctx has to leave time for the whole backup.
func (c *Client) Backup(ctx context.Context, w io.Writer) error {
	r := request(http.MethodPost, clusterPath+"/backup")
	r.Wait, r.Refused = changeTime, withLeaders
	r.Download = func(body io.Reader) error {
		arriving := io.TeeReader(body, w)
		if err := checkBackup(arriving); err != nil {
			return err
		}
		_, err := io.Copy(io.Discard, arriving)
		return err
	}
	return c.do(ctx, r, nil)
}

// LeadershipSplitError is the error of a Backup that the server has refused with
// domain.ErrLeadershipSplit, because no node leads every shard.
type LeadershipSplitError struct {
	// Leaders has the leader of each shard. It is never empty.
	Leaders []ShardLeader

	err error
}

// ShardLeader is the leader of one shard.
type ShardLeader struct {
	Shard  int    `json:"shard"`
	NodeID string `json:"nodeId"`
}

func (e *LeadershipSplitError) Error() string { return e.err.Error() }

// Unwrap returns the *domain.Error.
func (e *LeadershipSplitError) Unwrap() error { return e.err }

// withLeaders returns the error of a backup with the leaders that the answer names.
func withLeaders(refusal error, body []byte) error {
	var split struct {
		Leaders []ShardLeader `json:"leaders"`
	}
	if !errors.Is(refusal, domain.ErrLeadershipSplit) || json.Unmarshal(body, &split) != nil || len(split.Leaders) == 0 {
		return refusal
	}
	return &LeadershipSplitError{Leaders: split.Leaders, err: refusal}
}

// flaw is why something is no whole backup.
type flaw string

func (f flaw) Error() string { return "this is no whole backup: " + string(f) }

// checkBackup reads a backup to its end and returns what is wrong with it.
func checkBackup(r io.Reader) error {
	from := &counter{Reader: r}
	b := &backup{from: from, tar: tar.NewReader(from)}
	err := b.read()
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return flaw(fmt.Sprintf("it ends after %d bytes", from.bytes))
	case errors.Is(err, tar.ErrHeader):
		return flaw(err.Error())
	default:
		return err
	}
}

// counter counts the bytes that are read.
type counter struct {
	io.Reader
	bytes int64
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.bytes += int64(n)
	return n, err
}

// backup is an archive that is being read.
type backup struct {
	from   *counter
	tar    *tar.Reader
	shards []*shardState
}

// shardState is what the archive has of the state of a shard.
type shardState struct {
	parts int
	bytes int64
	sum   hash.Hash
}

// read goes through the entries. When the archive ends too early, the error is io.EOF or
// io.ErrUnexpectedEOF.
func (b *backup) read() error {
	if err := b.format(); err != nil {
		return err
	}
	for {
		header, err := b.tar.Next()
		if err != nil {
			return err
		}
		if header.Name == manifestEntry {
			return b.manifest()
		}
		if err := b.part(header.Name); err != nil {
			return err
		}
	}
}

// format reads the first entry.
func (b *backup) format() error {
	header, err := b.tar.Next()
	if err != nil {
		return err
	}
	if header.Name != formatEntry {
		return flaw(fmt.Sprintf("it begins with %q", header.Name))
	}
	content, err := io.ReadAll(io.LimitReader(b.tar, 64))
	if err != nil {
		return err
	}
	if format := strings.TrimSpace(string(content)); format != knownFormat {
		return fmt.Errorf("the backup has the format %q, and this release of the client knows only %s", format, knownFormat)
	}
	return nil
}

// part reads the next part of a shard: of the last one, or the first part of another.
func (b *backup) part(name string) error {
	last := len(b.shards) - 1
	if last < 0 || name != partName(last, b.shards[last].parts) {
		last++
		b.shards = append(b.shards, &shardState{sum: sha256.New()})
	}
	shard := b.shards[last]
	if want := partName(last, shard.parts); name != want {
		return flaw(fmt.Sprintf("it has %q in the place of %q", name, want))
	}
	n, err := io.Copy(shard.sum, b.tar)
	shard.parts++
	shard.bytes += n
	return err
}

func partName(shard, part int) string { return fmt.Sprintf("shard-%d.snap.%06d", shard, part) }

// manifest reads the last entry and compares it with what came before.
func (b *backup) manifest() error {
	content, err := io.ReadAll(io.LimitReader(b.tar, 16<<20))
	if err != nil {
		return err
	}
	if err := b.end(); err != nil {
		return err
	}
	var says struct {
		NumShards int `json:"numShards"`
		Shards    []struct {
			Bytes  int64  `json:"bytes"`
			SHA256 string `json:"sha256"`
		} `json:"shards"`
	}
	if err := json.Unmarshal(content, &says); err != nil {
		return flaw(fmt.Sprintf("its manifest cannot be read: %v", err))
	}
	if says.NumShards != len(b.shards) || len(says.Shards) != len(b.shards) {
		return flaw(fmt.Sprintf("it has %d of %d shards", len(b.shards), says.NumShards))
	}
	for i, shard := range b.shards {
		if says.Shards[i].Bytes != shard.bytes || says.Shards[i].SHA256 != hex.EncodeToString(shard.sum.Sum(nil)) {
			return flaw(fmt.Sprintf("the state of shard %d is not the one in its manifest", i))
		}
	}
	return nil
}

// end reads what comes after the last entry.
func (b *backup) end() error {
	before := b.from.bytes
	header, err := b.tar.Next()
	switch {
	case err == nil:
		return flaw(fmt.Sprintf("%q follows its manifest", header.Name))
	case !errors.Is(err, io.EOF):
		return err
	case b.from.bytes-before < tarEnd:
		return io.ErrUnexpectedEOF // the package tar is content with that
	}
	return nil
}
