package pebble

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// auditKeyPrefix starts the key of every audit record. The tenant, the time of
// the record in nanoseconds and its ID follow:
//
//	codeq/admin/audit/<tenant>/<at_be8>/<id>
//
// so the records of a tenant are one span in the order of their time. The span
// has no record of another tenant, because a tenant ID holds no slash
// (authclaims.ResolveTenantID). What follows the tenant is the position of a
// record. Positions compare by time and then by ID, also those of two tenants.
const auditKeyPrefix = "codeq/admin/audit/"

// auditTimeLen is the width of the time in a position.
const auditTimeLen = 8

// auditPrefix is what the keys of the records of a tenant start with.
func auditPrefix(tenantID string) []byte {
	return []byte(auditKeyPrefix + tenantSeg(tenantID) + "/")
}

// auditPrefixOf returns the part of a key that is the auditPrefix of its tenant.
func auditPrefixOf(key []byte) []byte {
	tenant := bytes.IndexByte(key[len(auditKeyPrefix):], '/')
	return key[:len(auditKeyPrefix)+tenant+1]
}

func auditKey(record audit.Record) []byte {
	key := append(auditPrefix(record.TenantID), auditTime(record.At)...)
	return append(append(key, '/'), record.ID...)
}

// auditTime encodes a time so that it sorts. A time that nanoseconds since 1970
// cannot hold, which only a query can name, is the nearest one that they can.
func auditTime(t time.Time) []byte {
	if latest := time.Unix(0, math.MaxInt64); t.After(latest) {
		t = latest
	}
	if earliest := time.Unix(0, 0); t.Before(earliest) {
		t = earliest
	}
	return be8(nonNegativeInt64(t.UnixNano()))
}

// ---------- writing ----------

// commitAudited commits b together with the audit record of the administrative
// action that ctx belongs to, when there is one: the trail then has the record
// if and only if the batch took effect. b has to be the whole action, and
// everything that the record says has to be noted before. An action that takes
// several commits leaves its record to AuditStore.Append.
func (d *DB) commitAudited(ctx context.Context, b *pebbledb.Batch) error {
	return commitAuditedWith(ctx, b, d.CommitBatch)
}

// commitAuditedWith is commitAudited for a caller that holds what CommitBatch
// would take, and so has a commit of its own.
func commitAuditedWith(ctx context.Context, b *pebbledb.Batch, commit func(*pebbledb.Batch) error) error {
	entry := audit.FromContext(ctx)
	entry.Stage(func(record audit.Record) error {
		payload, err := json.Marshal(record)
		if err != nil {
			return err
		}
		return b.Set(auditKey(record), payload, nil)
	})
	if err := commit(b); err != nil {
		return err
	}
	entry.Applied()
	return nil
}

// SetAudited is Set, with the audit record of the action that ctx belongs to
// in the same batch.
func (d *DB) SetAudited(ctx context.Context, key, value []byte) error {
	b := d.Batch()
	defer b.Close()
	if err := b.Set(key, value, nil); err != nil {
		return err
	}
	return d.commitAudited(ctx, b)
}

// DeleteAudited is Delete, with the audit record of the action that ctx
// belongs to in the same batch.
func (d *DB) DeleteAudited(ctx context.Context, key []byte) error {
	b := d.Batch()
	defer b.Close()
	if err := b.Delete(key, nil); err != nil {
		return err
	}
	return d.commitAudited(ctx, b)
}

// AuditStore appends to the trail of administrative actions and reads it. A
// record that was written with its action is in the shard of that action, so a
// listing merges the shards.
type AuditStore struct {
	shards []*DB
}

// NewAuditStore builds the trail over every shard of the node.
func NewAuditStore(shards ...*DB) *AuditStore {
	return &AuditStore{shards: shards}
}

// Append writes a record that came with no batch. It goes to the first shard
// that this node leads. A node that leads none cannot keep a record: it only
// refuses actions, and sends the others to a leader.
//
// How an announced action ended goes over its record, in the shard that has it.
// When this node does not lead that shard any more, Append fails: in another
// shard it would be a second record that contradicts the first.
func (s *AuditStore) Append(record audit.Record) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode audit record: %w", err)
	}
	key := auditKey(record)
	shards, err := s.placesFor(key)
	if err != nil {
		return fmt.Errorf("look for the audit record: %w", err)
	}
	for _, shard := range shards {
		if err = shard.Set(key, payload); !isNotLeader(err) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("append audit record: %w", err)
	}
	return nil
}

// placesFor returns the shards that can take the record under key: the one that
// has it, or else all of them.
func (s *AuditStore) placesFor(key []byte) ([]*DB, error) {
	for i, shard := range s.shards {
		switch _, err := shard.Get(key); {
		case err == nil:
			return s.shards[i : i+1], nil
		case !errors.Is(err, ErrNotFound):
			return nil, err
		}
	}
	return s.shards, nil
}

// ---------- reading ----------

// List returns one page of the trail of a tenant, or of all of them, the newest
// record first. With a filter it ends after maxFilteredReads records, so the
// page can be short, or empty, and still have a cursor.
//
// The cursor is the position of the last record that a page looked at. It
// names no tenant, so it reads nothing but the trail of the caller.
func (s *AuditStore) List(ctx context.Context, query audit.Query) (audit.Page, error) {
	span, err := auditSpanOf(query)
	if err != nil {
		return audit.Page{}, err
	}
	var streams []*auditStream
	for _, shard := range s.shards {
		it, err := shard.Iter([]byte(auditKeyPrefix), prefixEnd([]byte(auditKeyPrefix)))
		if err != nil {
			return audit.Page{}, err
		}
		defer it.Close()
		found, err := auditStreams(ctx, it, query, span)
		if err != nil {
			return audit.Page{}, err
		}
		streams = append(streams, found...)
	}
	return mergeAudit(streams, query)
}

// auditSpan holds the positions a listing reads: from lower on, and before
// upper. nil is no bound.
type auditSpan struct{ lower, upper []byte }

func auditSpanOf(query audit.Query) (auditSpan, error) {
	var span auditSpan
	if !query.Since.IsZero() {
		span.lower = auditTime(query.Since)
	}
	if !query.Until.IsZero() {
		span.upper = auditTime(query.Until)
	}
	if query.Cursor == "" {
		return span, nil
	}
	seen, err := base64.RawURLEncoding.DecodeString(query.Cursor)
	if err != nil || len(seen) <= auditTimeLen+1 || seen[auditTimeLen] != '/' {
		return auditSpan{}, domain.ErrInvalidCursor
	}
	if span.upper == nil || bytes.Compare(seen, span.upper) < 0 {
		span.upper = seen
	}
	return span, nil
}

// auditStream reads the records that one tenant has in one shard, the newest
// first.
type auditStream struct {
	// it is the iterator of the shard. All streams of the shard move it.
	it     *pebbledb.Iterator
	prefix []byte
	// lower is the first key of the span.
	lower []byte
	// key is where the stream stands: at first the end of the span, and then
	// the key of record.
	key    []byte
	record audit.Record
}

// auditStreams returns a stream for every tenant of the query that has records
// in the span.
func auditStreams(ctx context.Context, it *pebbledb.Iterator, query audit.Query, span auditSpan) ([]*auditStream, error) {
	prefixes := [][]byte{auditPrefix(query.TenantID)}
	if query.AllTenants {
		var err error
		if prefixes, err = auditPrefixes(it); err != nil {
			return nil, err
		}
	}
	var streams []*auditStream
	for _, prefix := range prefixes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stream := &auditStream{it: it, prefix: prefix, lower: append(bytes.Clone(prefix), span.lower...), key: prefixEnd(prefix)}
		if span.upper != nil {
			stream.key = append(bytes.Clone(prefix), span.upper...)
		}
		found, err := stream.next()
		if err != nil {
			return nil, err
		}
		if found {
			streams = append(streams, stream)
		}
	}
	return streams, nil
}

// auditPrefixes returns the prefix of every tenant that has a record in the
// shard of it. It seeks from tenant to tenant.
func auditPrefixes(it *pebbledb.Iterator) ([][]byte, error) {
	var prefixes [][]byte
	for valid := it.First(); valid; valid = it.SeekGE(prefixEnd(prefixes[len(prefixes)-1])) {
		prefixes = append(prefixes, bytes.Clone(auditPrefixOf(it.Key())))
	}
	return prefixes, it.Error()
}

// next moves to the newest record before the key and reports whether the span
// has one.
func (s *auditStream) next() (bool, error) {
	var valid bool
	if s.it.Valid() && bytes.Equal(s.it.Key(), s.key) {
		valid = s.it.Prev()
	} else { // another stream moved the iterator
		valid = s.it.SeekLT(s.key)
	}
	if !valid || bytes.Compare(s.it.Key(), s.lower) < 0 {
		return false, s.it.Error()
	}
	s.key = append(s.key[:0], s.it.Key()...)
	s.record = audit.Record{}
	if err := json.Unmarshal(s.it.Value(), &s.record); err != nil {
		return false, fmt.Errorf("decode audit record %q: %w", s.key, err)
	}
	return true, nil
}

func (s *auditStream) position() []byte { return s.key[len(s.prefix):] }

func (s *auditStream) compare(other *auditStream) int {
	return bytes.Compare(s.position(), other.position())
}

// mergeAudit fills a page with the newest records of the streams that the query
// selects.
func mergeAudit(streams []*auditStream, query audit.Query) (audit.Page, error) {
	page := audit.Page{Records: []audit.Record{}}
	slices.SortFunc(streams, (*auditStream).compare)
	var last []byte
	for reads := 0; len(streams) > 0; reads++ {
		if len(page.Records) == query.Limit || reads == maxFilteredReads {
			page.NextCursor = base64.RawURLEncoding.EncodeToString(last)
			break
		}
		newest := streams[len(streams)-1]
		streams = streams[:len(streams)-1]
		last = append(last[:0], newest.position()...)
		if query.Selects(newest.record) {
			page.Records = append(page.Records, newest.record)
		}
		more, err := newest.next()
		if err != nil {
			return audit.Page{}, err
		}
		if more {
			at, _ := slices.BinarySearchFunc(streams, newest, (*auditStream).compare)
			streams = slices.Insert(streams, at, newest)
		}
	}
	return page, nil
}
