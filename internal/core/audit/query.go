package audit

import (
	"strings"
	"time"
)

// Bounds of one page of the trail.
const (
	DefaultPageSize = 100
	MaxPageSize     = 500
)

// Query selects records of the trail. The newest one comes first.
type Query struct {
	// TenantID is the tenant whose records are read. AllTenants reads those of
	// every tenant instead.
	TenantID   string
	AllTenants bool
	// Since and Until bound the time of a record: at or after Since, and
	// before Until. A zero time is no bound.
	Since, Until time.Time
	// Action, Actor and Target select the records of one action, of one actor
	// and of one target. Empty selects all of them.
	Action Action
	Actor  string
	Target string
	// Limit is the size of the page, and Cursor the NextCursor of the page
	// before it.
	Limit  int
	Cursor string
}

// Selects reports whether r has the action, the actor and the target of the
// query. A command names the same queue in any case, so a target is compared that
// way. The case of a token's subject matters, so an actor is not.
func (q Query) Selects(r Record) bool {
	return (q.Action == "" || q.Action == r.Action) &&
		(q.Actor == "" || q.Actor == r.Actor) &&
		(q.Target == "" || strings.EqualFold(q.Target, r.Target))
}

// Page is one page of the trail.
type Page struct {
	Records []Record `json:"records"`
	// NextCursor continues the listing. It is empty on the last page only: a
	// page of a filtered listing can be short, or empty, and still have one.
	NextCursor string `json:"nextCursor,omitempty"`
}
