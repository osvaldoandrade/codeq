package archive

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

const (
	maxVersionSize  = 64
	maxManifestSize = 16 << 20
	// trailerSize is how many zero bytes end a tar archive.
	trailerSize = 1024
)

// Verify reads an archive to its end and returns its manifest. The error says
// what is wrong with it: a NotAnArchiveError, a FormatError, an IncompleteError
// or a DamagedError, or else the error of r or the reason why ctx has ended.
func Verify(ctx context.Context, r io.Reader) (Manifest, error) { return Read(ctx, r, nil) }

// Read is Verify that hands the state of each shard to shard on the way. What
// shard does not read, Read does. An error of shard ends it.
//
// Whether the archive is whole is known at its end. Whoever keeps what shard
// was given verifies the archive before.
func Read(ctx context.Context, r io.Reader, shard func(index int, entries statestream.Entries) error) (Manifest, error) {
	a := reader{source: &source{ctx: ctx, r: r}}
	a.tar = tar.NewReader(a.source)
	if err := a.version(); err != nil {
		return Manifest{}, err
	}
	for {
		if err := a.next(); err != nil {
			return Manifest{}, err
		}
		if a.entry == manifestName {
			break
		}
		if err := a.shard(shard); err != nil {
			return Manifest{}, err
		}
	}
	m, err := a.manifest()
	if err != nil {
		return Manifest{}, err
	}
	return m, a.compare(m)
}

// reader goes through the entries of an archive.
type reader struct {
	source *source
	tar    *tar.Reader
	// entry is the name of the entry tar is at. It is ahead of the shards: the
	// end of a stream shows by the entry behind it.
	entry string
	ahead bool
	// shards and cluster are what the archive holds, to compare the manifest
	// with.
	shards  []Shard
	cluster []byte
}

// source is what an archive is read from.
type source struct {
	ctx context.Context
	r   io.Reader
	// n is how many bytes were read.
	n int64
}

func (s *source) Read(p []byte) (int, error) {
	if s.ctx.Err() != nil {
		return 0, context.Cause(s.ctx)
	}
	n, err := s.r.Read(p)
	s.n += int64(n)
	return n, err
}

// next moves on to the next entry, unless the last stream has done so.
func (a *reader) next() error {
	if a.ahead {
		a.ahead = false
		return nil
	}
	header, err := a.tar.Next()
	if err != nil {
		return a.explain(err, "the state of the first shard")
	}
	a.entry = header.Name
	return nil
}

// explain says what an error of the tar reader means. missing is what the
// archive has to go on with.
func (a *reader) explain(err error, missing string) error {
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return &IncompleteError{Missing: missing}
	case errors.Is(err, tar.ErrHeader), errors.Is(err, tar.ErrFieldTooLong):
		return &DamagedError{Reason: "no entry of the archive follows " + a.entry, Err: err}
	}
	return fmt.Errorf("read the backup: %w", err)
}

// version reads the first entry. Everything behind it depends on it.
func (a *reader) version() error {
	header, err := a.tar.Next()
	switch {
	case errors.Is(err, io.EOF) && a.source.n == 0:
		return &NotAnArchiveError{Reason: "it is empty"}
	case errors.Is(err, tar.ErrHeader):
		return &NotAnArchiveError{Reason: "it is no tar archive"}
	case err != nil:
		return a.explain(err, "the version of its format")
	case header.Name != versionName:
		return &NotAnArchiveError{Reason: fmt.Sprintf("it begins with %q and not with %q", header.Name, versionName)}
	}
	a.entry = header.Name
	content, err := a.content(maxVersionSize)
	if err != nil {
		return err
	}
	if found := strings.TrimSpace(string(content)); found != strconv.Itoa(FormatVersion) {
		return &FormatError{Found: found}
	}
	return nil
}

// content reads the entry tar is at, of at most limit bytes.
func (a *reader) content(limit int64) ([]byte, error) {
	content, err := io.ReadAll(io.LimitReader(a.tar, limit+1))
	if err != nil {
		return nil, a.explain(err, "the end of "+a.entry)
	}
	if int64(len(content)) > limit {
		return nil, &DamagedError{Reason: a.entry + " is too large"}
	}
	return content, nil
}

// shard reads the stream of the next shard, whose first part tar is at.
func (a *reader) shard(visit func(index int, entries statestream.Entries) error) error {
	index := len(a.shards)
	if a.entry != partName(index, 0) {
		return &DamagedError{Reason: fmt.Sprintf("%q is in the place of %q", a.entry, partName(index, 0))}
	}
	parts := &partReader{archive: a, shard: index, sum: sha256.New()}
	state := &entries{}
	var visitErr error
	if state.stream, state.err = statestream.NewReader(parts); state.err == nil && visit != nil {
		visitErr = visit(index, state)
	}
	if state.err == nil && visitErr != nil {
		return visitErr
	}
	state.drain()
	if state.err == nil {
		// Nothing follows the last entry of a stream, but the checksum is over
		// all there is.
		_, state.err = io.Copy(io.Discard, parts)
	}
	switch {
	case parts.err != nil:
		return parts.err
	case state.err != nil:
		return &DamagedError{Reason: fmt.Sprintf("the state of shard %d cannot be read", index), Err: state.err}
	}
	if index == 0 {
		a.cluster = state.cluster
	}
	a.shards = append(a.shards, Shard{Index: index, Bytes: parts.bytes, SHA256: hex.EncodeToString(parts.sum.Sum(nil))})
	return nil
}

// entries is the state of a shard, as shard gets it.
type entries struct {
	stream *statestream.Reader
	// cluster is the value of the cluster record, once it was read.
	cluster []byte
	// err is why the stream cannot be read. It is kept apart from the errors
	// of whoever reads the entries.
	err error
}

// Next returns the next entry, see statestream.Reader.
func (e *entries) Next() (key, value []byte, err error) {
	key, value, err = e.stream.Next()
	if err != nil {
		if !errors.Is(err, io.EOF) {
			e.err = err
		}
		return nil, nil, err
	}
	if string(key) == statestream.ClusterKey {
		e.cluster = bytes.Clone(value)
	}
	return key, value, nil
}

// drain reads what is left.
func (e *entries) drain() {
	for e.err == nil {
		if _, _, err := e.Next(); err != nil {
			return
		}
	}
}

// partReader puts the parts of a shard together. It ends before the first entry
// that is not the next part.
type partReader struct {
	archive *reader
	shard   int
	part    int
	sum     hash.Hash
	bytes   int64
	// err is what is wrong with the archive, in contrast to the stream in it.
	err error
}

func (p *partReader) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for p.err == nil && !p.archive.ahead {
		n, err := p.archive.tar.Read(b)
		p.sum.Write(b[:n]) // a hash returns no error
		p.bytes += int64(n)
		if err != nil {
			p.err = p.partEnded(err)
		}
		if n > 0 {
			return n, nil
		}
	}
	if p.err != nil {
		return 0, p.err
	}
	return 0, io.EOF
}

// partEnded moves on to the entry behind a part that was read to its end.
func (p *partReader) partEnded(err error) error {
	a := p.archive
	if !errors.Is(err, io.EOF) {
		return a.explain(err, "the end of "+a.entry)
	}
	header, err := a.tar.Next()
	if err != nil {
		return a.explain(err, "its manifest")
	}
	p.part++
	a.entry, a.ahead = header.Name, header.Name != partName(p.shard, p.part)
	return nil
}

// manifest reads the last entry and the end of the archive.
func (a *reader) manifest() (Manifest, error) {
	content, err := a.content(maxManifestSize)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(content, &m); err != nil {
		return Manifest{}, &DamagedError{Reason: "the manifest cannot be read", Err: err}
	}
	if m.FormatVersion != FormatVersion {
		return Manifest{}, &FormatError{Found: strconv.Itoa(m.FormatVersion)}
	}
	// The tar reader is content with an archive that just stops here.
	before := a.source.n
	header, err := a.tar.Next()
	switch {
	case err == nil:
		return Manifest{}, &DamagedError{Reason: fmt.Sprintf("%q follows the manifest", header.Name)}
	case !errors.Is(err, io.EOF) || a.source.n-before < trailerSize:
		return Manifest{}, a.explain(err, "its last byte")
	}
	return m, nil
}

// compare checks what the archive holds against its manifest.
func (a *reader) compare(m Manifest) error {
	if m.NumShards != len(a.shards) || len(m.Shards) != len(a.shards) {
		return &DamagedError{Reason: fmt.Sprintf("the manifest names %d shards and describes %d, and the archive holds %d", m.NumShards, len(m.Shards), len(a.shards))}
	}
	for i, found := range a.shards {
		named := m.Shards[i]
		if named.Index != i || named.Bytes != found.Bytes || named.SHA256 != found.SHA256 {
			return &DamagedError{Reason: fmt.Sprintf("the state of shard %d is %d bytes with the SHA-256 %s, and the manifest says shard %d with %d bytes and %s",
				i, found.Bytes, found.SHA256, named.Index, named.Bytes, named.SHA256)}
		}
	}
	record, err := clusterversion.DecodeState(a.cluster)
	if err != nil {
		return &DamagedError{Reason: "the state has no cluster record", Err: err}
	}
	if record.ID != m.ClusterID || record.Version != m.ClusterVersion {
		return &DamagedError{Reason: fmt.Sprintf("the state is of cluster %s at version %d, and the manifest says %s at %d",
			record.ID, record.Version, m.ClusterID, m.ClusterVersion)}
	}
	return nil
}
