package pebble

import (
	"bytes"
	"encoding/binary"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
)

// The keys of the outbox (outbox.go). A tenant, the hash of a destination and
// the IDs of a task and of an event hold no slash. Every time is eight raw bytes,
// milliseconds since 1970, so a key with two of them is read from its end.
const (
	pOutboxBody    = namespace + "outbox/body/"
	pOutboxContent = namespace + "outbox/content/"
	pOutboxDue     = namespace + "outbox/due/"
	pOutboxFailed  = namespace + "outbox/failed/"
)

func keyOutboxBody(eventID string) []byte { return []byte(pOutboxBody + eventID) }

// contentBefore covers the content that nobody may keep at the given time. It ends
// before the content that goes in that very millisecond.
func contentBefore(at time.Time) (lower, upper []byte) {
	return []byte(pOutboxContent), append([]byte(pOutboxContent), be8(unixMillis(at))...)
}

func keyOutboxContent(until time.Time, eventID string) []byte {
	_, key := contentBefore(until)
	return append(append(key, '/'), eventID...)
}

// prefixLane covers the pending callbacks of a lane, in the order in which they
// are due.
func prefixLane(lane callback.Lane) []byte {
	return []byte(pOutboxDue + tenantSeg(lane.TenantID) + "/" + lane.Destination + "/")
}

// keyLaneFrom sorts before the callbacks of lane that are due at or after from.
func keyLaneFrom(lane callback.Lane, from time.Time) []byte {
	return append(prefixLane(lane), be8(unixMillis(from))...)
}

func keyOutboxDue(d *callback.Delivery) []byte {
	key := append(keyLaneFrom(d.Lane(), d.DueAt), '/')
	key = append(key, be8(unixMillis(d.OccurredAt))...)
	key = append(key, '/')
	return append(key, d.ID...)
}

// prefixOutboxFailed covers the callbacks of a task that were given up.
func prefixOutboxFailed(tenantID, taskID string) []byte {
	return []byte(pOutboxFailed + tenantSeg(tenantID) + "/" + taskID + "/")
}

func keyOutboxFailed(d *callback.Delivery) []byte {
	return append(prefixOutboxFailed(d.TenantID, d.TaskID), d.ID...)
}

// prefixOutboxState covers the callbacks of a tenant that are in state.
func prefixOutboxState(tenantID string, state callback.State) []byte {
	if state == callback.StateFailed {
		return []byte(pOutboxFailed + tenantSeg(tenantID) + "/")
	}
	return []byte(pOutboxDue + tenantSeg(tenantID) + "/")
}

// owedKey is the key of a pending callback, taken apart.
type owedKey struct {
	callback.LaneDue
	eventID string
}

// readOwedKey reverses keyOutboxDue.
func readOwedKey(key []byte) owedKey {
	const behindLane = 1 + scoreLen + 1 + scoreLen + 1 // /<due>/<occurred>/
	idAt := bytes.LastIndexByte(key, '/') + 1
	laneEnd := idAt - behindLane
	lane := key[len(pOutboxDue):laneEnd]
	slash := bytes.LastIndexByte(lane, '/')
	read := owedKey{eventID: string(key[idAt:])}
	read.Lane = callback.Lane{TenantID: string(lane[:slash]), Destination: string(lane[slash+1:])}
	if read.TenantID == emptyTenant {
		read.TenantID = ""
	}
	read.DueAt = millisAt(key[laneEnd+1:])
	return read
}

// occurredAt reads from the key of a pending callback when its event occurred.
func occurredAt(key []byte) time.Time {
	return millisAt(key[bytes.LastIndexByte(key, '/')-scoreLen:])
}

// unixMillis encodes the times of the outbox. A second would be too coarse for
// the order of callbacks that are due one after the other.
func unixMillis(t time.Time) uint64 { return nonNegativeInt64(t.UnixMilli()) }

// millisAt reads the time that b starts with.
func millisAt(b []byte) time.Time {
	millis, _ := storedInt64(binary.BigEndian.Uint64(b))
	return time.UnixMilli(millis).UTC()
}
