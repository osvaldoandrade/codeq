package queuetopic

const (
	maxDispatchRate   = 100000
	minDispatchRate   = 0.001
	maxDispatchBurst  = 100000
	maxInFlightPerKey = 10000

	fieldDispatchRate      = "maxDispatchPerSecond"
	fieldDispatchBurst     = "dispatchBurst"
	fieldMaxInFlightPerKey = "maxInFlightPerKey"
	fieldOrdered           = "ordered"
)

// Dispatch is the part of a policy that says how the tasks of the queue are
// handed out (ADR 0021). The zero value restricts nothing.
type Dispatch struct {
	// MaxDispatchPerSecond is how many tasks of the queue are delivered per
	// second in the long run. Fractions are allowed: 0.5 is one task every two
	// seconds.
	MaxDispatchPerSecond float64 `json:"maxDispatchPerSecond,omitempty"`
	// DispatchBurst is how many tasks may be delivered at once after a quiet time.
	// Without it, that is what MaxDispatchPerSecond allows in one second, and at
	// least one task.
	DispatchBurst int `json:"dispatchBurst,omitempty"`
	// MaxInFlightPerKey is how many tasks with the same concurrencyKey may be in
	// progress at once, for a task that brings no limit of its own. Without it
	// that is 1.
	MaxInFlightPerKey int `json:"maxInFlightPerKey,omitempty"`
	// Ordered delivers the tasks of a concurrencyKey one at a time and in the
	// order of their creation, whatever limits they bring along. The queue has a
	// single priority then.
	Ordered bool `json:"ordered,omitempty"`
}

// Burst is the burst in force: DispatchBurst or its default.
func (d Dispatch) Burst() float64 {
	if d.DispatchBurst > 0 {
		return float64(d.DispatchBurst)
	}
	return max(1, d.MaxDispatchPerSecond)
}

// validateDispatch checks d for a queue with the given number of priority tiers.
func (d Dispatch) validateDispatch(tiers int) error {
	if err := d.validateRate(); err != nil {
		return err
	}
	if d.MaxInFlightPerKey < 0 || d.MaxInFlightPerKey > maxInFlightPerKey {
		return &ValidationError{Field: fieldMaxInFlightPerKey, Message: "must be between 0 and 10000"}
	}
	if !d.Ordered {
		return nil
	}
	if d.MaxInFlightPerKey > 1 {
		return &ValidationError{Field: fieldMaxInFlightPerKey, Message: "must be 0 or 1 when ordered is true: the tasks of a key run one at a time"}
	}
	if tiers != 1 {
		return &ValidationError{Field: fieldOrdered, Message: "requires a single priority in priorityTiers: a task of a higher priority would pass the ones before it"}
	}
	return nil
}

func (d Dispatch) validateRate() error {
	if d.MaxDispatchPerSecond != 0 && (d.MaxDispatchPerSecond < minDispatchRate || d.MaxDispatchPerSecond > maxDispatchRate) {
		return &ValidationError{Field: fieldDispatchRate, Message: "must be 0, or between 0.001 and 100000"}
	}
	if d.DispatchBurst < 0 || d.DispatchBurst > maxDispatchBurst {
		return &ValidationError{Field: fieldDispatchBurst, Message: "must be between 0 and 100000"}
	}
	if d.DispatchBurst > 0 && d.MaxDispatchPerSecond == 0 {
		return &ValidationError{Field: fieldDispatchBurst, Message: "requires maxDispatchPerSecond"}
	}
	return nil
}
