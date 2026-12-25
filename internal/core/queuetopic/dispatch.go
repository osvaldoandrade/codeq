package queuetopic

const (
	maxDispatchRate  = 100000
	minDispatchRate  = 0.001
	maxDispatchBurst = 100000

	fieldDispatchRate  = "maxDispatchPerSecond"
	fieldDispatchBurst = "dispatchBurst"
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
}

// Burst is the burst in force: DispatchBurst or its default.
func (d Dispatch) Burst() float64 {
	if d.DispatchBurst > 0 {
		return float64(d.DispatchBurst)
	}
	return max(1, d.MaxDispatchPerSecond)
}

func (d Dispatch) validateDispatch() error {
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
