package callbacks

import (
	"container/list"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
)

// maxLanes is how many lanes a courier keeps in mind. The callbacks in others wait
// in the store until there is room. When nothing in the agenda can get a slot, the
// courier looks at every lane to find that out, which should not cost more than a
// delivery does.
const maxLanes = 4096

// agenda says where a courier has to look next. It knows the lanes in which a
// callback waits and since when, and nothing of the callbacks themselves.
//
// Tenants take turns, and so do the destinations of a tenant. A tenant with a
// million callbacks, or with a thousand receivers that are down, is served as
// often as one with a single callback.
type agenda struct {
	tenants map[string]*tenant
	// line holds the tenants. The one that was served last is at the back.
	line  *list.List
	lanes int
	// missed is set when a lane found no room or lost it to another one.
	missed bool
}

type tenant struct {
	place *list.Element // in agenda.line
	// lanes holds the lanes by destination, and line in the order of their turns.
	lanes map[string]*lane
	line  *list.List
}

type lane struct {
	callback.Lane
	place *list.Element // in tenant.line
	// from is when the first callback is due that is not in progress.
	from time.Time
	// hold is until when the lane waits although something is due.
	hold time.Time
}

func newAgenda() *agenda { return &agenda{tenants: map[string]*tenant{}, line: list.New()} }

// readyAt is when the courier can go on with the lane.
func (l *lane) readyAt() time.Time {
	if l.hold.After(l.from) {
		return l.hold
	}
	return l.from
}

// add notes that a callback of a lane is due at the given time.
func (a *agenda) add(at callback.LaneDue) {
	t := a.tenants[at.TenantID]
	if t != nil {
		if known := t.lanes[at.Destination]; known != nil {
			if at.DueAt.Before(known.from) {
				known.from = at.DueAt
			}
			return
		}
	}
	if a.lanes >= maxLanes {
		a.missed = true
		if !a.makeRoom(t) {
			return
		}
	}
	if t == nil {
		t = &tenant{lanes: map[string]*lane{}, line: list.New()}
		t.place = a.line.PushBack(t)
		a.tenants[at.TenantID] = t
	}
	l := &lane{Lane: at.Lane, from: at.DueAt}
	l.place = t.line.PushBack(l)
	t.lanes[at.Destination] = l
	a.lanes++
}

// makeRoom drops a lane of a tenant that has more than its share, for a new one of
// t. It returns false when t has its share, so nobody can fill the agenda alone.
func (a *agenda) makeRoom(t *tenant) bool {
	sharing, has := len(a.tenants), 0
	if t == nil {
		sharing++
	} else {
		has = len(t.lanes)
	}
	share := maxLanes / sharing
	if has >= share {
		return false
	}
	for e := a.line.Front(); e != nil; e = e.Next() {
		if other := e.Value.(*tenant); len(other.lanes) > share {
			a.drop(other.line.Back().Value.(*lane))
			return true
		}
	}
	return false
}

// drop forgets a lane.
func (a *agenda) drop(l *lane) {
	t := a.tenants[l.TenantID]
	t.line.Remove(l.place)
	delete(t.lanes, l.Destination)
	a.lanes--
	if len(t.lanes) == 0 {
		a.line.Remove(t.place)
		delete(a.tenants, l.TenantID)
	}
}

// next returns the lane whose turn it is, of those that are ready and for which
// take gets slots, and how many it got. The lane is nil when there is none.
func (a *agenda) next(now time.Time, take func(destination string) int) (*lane, int) {
	for e := a.line.Front(); e != nil; e = e.Next() {
		t := e.Value.(*tenant)
		for p := t.line.Front(); p != nil; p = p.Next() {
			l := p.Value.(*lane)
			if l.readyAt().After(now) {
				continue
			}
			if n := take(l.Destination); n > 0 {
				t.line.MoveToBack(p)
				a.line.MoveToBack(e)
				return l, n
			}
		}
	}
	return nil, 0
}

// readyAfter returns when the first lane is ready that is not ready at now, or the
// zero time when there is none.
func (a *agenda) readyAfter(now time.Time) (first time.Time) {
	for _, t := range a.tenants {
		for _, l := range t.lanes {
			if at := l.readyAt(); at.After(now) && (first.IsZero() || at.Before(first)) {
				first = at
			}
		}
	}
	return first
}
