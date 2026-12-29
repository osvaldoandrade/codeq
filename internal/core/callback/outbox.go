package callback

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// Lane is a line of deliveries that wait for nobody but each other: those of one
// tenant to one destination. A receiver that is slow or down holds up its own
// lanes only.
type Lane struct {
	TenantID string
	// Destination stands for the host and the port of the webhooks. It is a
	// hash of a fixed length, so it can be a part of a key whatever a URL says.
	Destination string
}

// destinationBytes is how much of the hash a Lane has. Two destinations with the
// same one would share a lane, which costs them nothing but their independence.
const destinationBytes = 8

// Lane returns the lane of d.
func (d Delivery) Lane() Lane {
	hash := sha256.Sum256([]byte(Destination(d.Webhook)))
	return Lane{TenantID: d.TenantID, Destination: hex.EncodeToString(hash[:destinationBytes])}
}

// LaneDue is a lane and when the first of its deliveries is due.
type LaneDue struct {
	Lane
	DueAt time.Time
}

// Owed is a delivery that is due, with the event as it is sent.
type Owed struct {
	Delivery
	Body []byte
}

// Page is one page of a listing of deliveries.
type Page struct {
	Deliveries []Delivery
	// NextCursor asks for the page after this one. It is empty on the last one.
	NextCursor string
}

// Backlog says how many deliveries there are in each state.
type Backlog struct {
	Pending, Failed int
	// Oldest is when the event occurred that waits the longest. It is the zero
	// time when none is pending.
	Oldest time.Time
}
