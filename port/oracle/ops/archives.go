package ops

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

// entry is a key of a store and its value, both in base64.
type entry [2][]byte

var archiveOps = []Op{
	{
		Name: "stream.write", In: "entries", Out: "stream", From: "internal/storage/statestream.Writer; entries are pairs of a key and a value in base64",
		Do: func(in Args) Answer {
			var stream bytes.Buffer
			if err := writeEntries(&stream, decoded[[]entry](in, 0)); err != nil {
				return refused(err)
			}
			return ok(stream.Bytes())
		},
	},
	{
		Name: "stream.read", In: "stream", Out: "entries why", From: "internal/storage/statestream.Reader; why is empty for a stream that ends as it has to",
		Do: func(in Args) Answer {
			reader, err := statestream.NewReader(bytes.NewReader(in.Bytes(0)))
			if err != nil {
				return refused(err)
			}
			entries, err := readEntries(reader)
			return ok(encoded(entries), problem(err))
		},
	},
	{
		Name: "archive.write", In: "manifest shards", Out: "archive manifest", From: "internal/archive.Write; shards are the entries of each shard",
		Do: func(in Args) Answer {
			shards := decoded[[][]entry](in, 1)
			var file bytes.Buffer
			manifest, err := archive.Write(&file, decoded[archive.Manifest](in, 0), func(shard int, w io.Writer) error { return writeEntries(w, shards[shard]) })
			if err != nil {
				return refused(err)
			}
			return ok(file.Bytes(), encoded(manifest))
		},
	},
	{
		Name: "archive.read", In: "archive", Out: "manifest shards", From: "internal/archive.Read, internal/archive.Verify",
		Do: readArchive,
	},
}

func problem(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func writeEntries(to io.Writer, entries []entry) error {
	writer, err := statestream.NewWriter(to)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := writer.Add(e[0], e[1]); err != nil {
			return err
		}
	}
	return writer.End()
}

func readEntries(from statestream.Entries) ([]entry, error) {
	entries := []entry{}
	for {
		key, value, err := from.Next()
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return entries, err
		}
		entries = append(entries, entry{bytes.Clone(key), bytes.Clone(value)})
	}
}

func readArchive(in Args) Answer {
	shards := [][]entry{}
	manifest, err := archive.Read(context.Background(), bytes.NewReader(in.Bytes(0)), func(_ int, from statestream.Entries) error {
		entries, err := readEntries(from)
		shards = append(shards, entries)
		return err
	})
	if err != nil {
		return refused(err)
	}
	return ok(encoded(manifest), encoded(shards))
}
