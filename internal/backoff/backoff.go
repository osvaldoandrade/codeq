package backoff

import (
	"math"
	"math/rand"
)

// Compute returns how many seconds a task waits for its next delivery under
// policy, after the given number of attempts. It never exceeds maxSeconds.
//
// The jittered policies draw from rng. With a nil rng they draw from the one
// source of the process, which is seeded at random and safe for concurrent
// use, so tasks that fail together do not retry together. A test that needs
// the same delays twice passes a source of its own.
func Compute(policy string, baseSeconds int, maxSeconds int, attempts int, rng *rand.Rand) int {
	if attempts < 0 {
		attempts = 0
	}
	if baseSeconds <= 0 {
		baseSeconds = 1
	}
	if maxSeconds <= 0 {
		maxSeconds = baseSeconds
	}
	draw := rand.Intn
	if rng != nil {
		draw = rng.Intn
	}
	switch policy {
	case "fixed":
		return min(baseSeconds, maxSeconds)
	case "linear":
		return min(baseSeconds*max(1, attempts), maxSeconds)
	case "exponential":
		return exponential(baseSeconds, maxSeconds, attempts)
	case "exp_equal_jitter":
		half := exponential(baseSeconds, maxSeconds, attempts) / 2
		return half + draw(half+1)
	default: // exp_full_jitter
		return draw(exponential(baseSeconds, maxSeconds, attempts) + 1)
	}
}

// exponential doubles the base with every attempt, up to maxSeconds. The limit
// applies before the conversion to int: after some sixty attempts the product
// no longer fits one, and the conversion could give a negative delay.
func exponential(baseSeconds, maxSeconds, attempts int) int {
	delay := float64(baseSeconds) * math.Pow(2, float64(attempts))
	if delay >= float64(maxSeconds) {
		return maxSeconds
	}
	return int(delay)
}
