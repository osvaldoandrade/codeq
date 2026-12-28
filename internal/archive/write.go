package archive

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"strconv"
	"time"
)

// Write writes an archive to w. m describes it, and m.Shards has every shard
// with all but the length and the checksum, which Write adds. For each of them,
// in this order, stream writes the state (statecopy.Write). Write returns the
// manifest it has written.
//
// After an error w holds an archive without its end, and a shard in the manifest has
// a checksum when all of it was written.
func Write(w io.Writer, m Manifest, stream func(shard int, w io.Writer) error) (Manifest, error) {
	out := entryWriter{tar: tar.NewWriter(w), at: m.CapturedAt()}
	m.FormatVersion, m.NumShards = FormatVersion, len(m.Shards)
	if err := out.write(versionName, []byte(strconv.Itoa(FormatVersion)+"\n")); err != nil {
		return m, err
	}
	m.Shards = append([]Shard(nil), m.Shards...)
	parts := partWriter{out: out, part: make([]byte, 0, PartSize)}
	for i := range m.Shards {
		parts.begin(i)
		if err := stream(i, &parts); err != nil {
			return m, fmt.Errorf("shard %d: %w", i, err)
		}
		if err := parts.end(); err != nil {
			return m, fmt.Errorf("shard %d: %w", i, err)
		}
		m.Shards[i].Index = i
		m.Shards[i].Bytes, m.Shards[i].SHA256 = parts.bytes, hex.EncodeToString(parts.sum.Sum(nil))
	}
	encoded, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, fmt.Errorf("encode the manifest: %w", err)
	}
	if err := out.write(manifestName, append(encoded, '\n')); err != nil {
		return m, err
	}
	if err := out.tar.Close(); err != nil {
		return m, fmt.Errorf("end the archive: %w", err)
	}
	return m, nil
}

// entryWriter writes entries of the archive.
type entryWriter struct {
	tar *tar.Writer
	at  time.Time
}

func (w entryWriter) write(name string, content []byte) error {
	header := tar.Header{
		Typeflag: tar.TypeReg, Name: name, Size: int64(len(content)),
		// Who unpacks the archive gets files that only they can read.
		Mode: 0o600, ModTime: w.at.Truncate(time.Second), Format: tar.FormatUSTAR,
	}
	if err := w.tar.WriteHeader(&header); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if _, err := w.tar.Write(content); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// partWriter cuts the stream of a shard into entries. It holds a part until it
// is full, because its length comes before its content.
type partWriter struct {
	out   entryWriter
	part  []byte
	shard int
	next  int
	sum   hash.Hash
	bytes int64
}

func (p *partWriter) begin(shard int) {
	p.shard, p.next, p.sum, p.bytes = shard, 0, sha256.New(), 0
}

// Write takes the next bytes of the stream.
func (p *partWriter) Write(b []byte) (int, error) {
	taken := 0
	for taken < len(b) {
		n := min(len(b)-taken, PartSize-len(p.part))
		p.part = append(p.part, b[taken:taken+n]...)
		taken += n
		if len(p.part) < PartSize {
			continue
		}
		if err := p.flush(); err != nil {
			return taken, err
		}
	}
	return taken, nil
}

// end writes what is left of the stream.
func (p *partWriter) end() error {
	if len(p.part) == 0 {
		return nil
	}
	return p.flush()
}

func (p *partWriter) flush() error {
	p.sum.Write(p.part) // a hash returns no error
	p.bytes += int64(len(p.part))
	if err := p.out.write(partName(p.shard, p.next), p.part); err != nil {
		return err
	}
	p.next++
	p.part = p.part[:0]
	return nil
}
