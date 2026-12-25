package backoff

import (
	"math/rand"
	"sync"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

func TestComputeFixed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		baseSeconds int
		maxSeconds  int
		attempts    int
		want        int
	}{
		{"base 5 max 10", 5, 10, 0, 5},
		{"base 5 max 10 many attempts", 5, 10, 100, 5},
		{"base exceeds max", 20, 10, 0, 10},
		{"zero base defaults to 1", 0, 10, 0, 1},
		{"negative base defaults to 1", -5, 10, 0, 1},
		{"zero max equals base", 5, 0, 0, 5},
		{"negative max equals base", 5, -1, 0, 5},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(42))
			got := Compute("fixed", tt.baseSeconds, tt.maxSeconds, tt.attempts, rng)
			if got != tt.want {
				t.Errorf("Compute(fixed) = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestComputeLinear(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		baseSeconds int
		maxSeconds  int
		attempts    int
		want        int
	}{
		{"zero attempts", 5, 100, 0, 5},
		{"one attempt", 5, 100, 1, 5},
		{"two attempts", 5, 100, 2, 10},
		{"three attempts", 5, 100, 3, 15},
		{"capped at max", 5, 20, 10, 20},
		{"negative attempts treated as zero", 5, 100, -1, 5},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(42))
			got := Compute("linear", tt.baseSeconds, tt.maxSeconds, tt.attempts, rng)
			if got != tt.want {
				t.Errorf("Compute(linear) = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestComputeExponential(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		baseSeconds int
		maxSeconds  int
		attempts    int
		wantMin     int
		wantMax     int
	}{
		{"zero attempts", 5, 1000, 0, 5, 5},
		{"one attempt", 5, 1000, 1, 10, 10},
		{"two attempts", 5, 1000, 2, 20, 20},
		{"three attempts", 5, 1000, 3, 40, 40},
		{"capped at max", 5, 50, 10, 50, 50},
		{"negative attempts treated as zero", 5, 1000, -1, 5, 5},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(42))
			got := Compute("exponential", tt.baseSeconds, tt.maxSeconds, tt.attempts, rng)
			if got < tt.wantMin || got > tt.wantMax {
				t.Errorf("Compute(exponential) = %d, want between %d and %d", got, tt.wantMin, tt.wantMax)
			}
		})
	}
}

func TestComputeExpEqualJitter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		baseSeconds int
		maxSeconds  int
		attempts    int
		wantMin     int
		wantMax     int
	}{
		{"zero attempts", 5, 1000, 0, 2, 5},
		{"one attempt", 5, 1000, 1, 5, 10},
		{"two attempts", 5, 1000, 2, 10, 20},
		{"capped at max", 5, 50, 10, 25, 50},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(42))
			got := Compute("exp_equal_jitter", tt.baseSeconds, tt.maxSeconds, tt.attempts, rng)
			if got < tt.wantMin || got > tt.wantMax {
				t.Errorf("Compute(exp_equal_jitter) = %d, want between %d and %d", got, tt.wantMin, tt.wantMax)
			}
		})
	}
}

func TestComputeExpFullJitter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		baseSeconds int
		maxSeconds  int
		attempts    int
		wantMin     int
		wantMax     int
	}{
		{"zero attempts", 5, 1000, 0, 0, 5},
		{"one attempt", 5, 1000, 1, 0, 10},
		{"two attempts", 5, 1000, 2, 0, 20},
		{"capped at max", 5, 50, 10, 0, 50},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rng := rand.New(rand.NewSource(42))
			got := Compute("exp_full_jitter", tt.baseSeconds, tt.maxSeconds, tt.attempts, rng)
			if got < tt.wantMin || got > tt.wantMax {
				t.Errorf("Compute(exp_full_jitter) = %d, want between %d and %d", got, tt.wantMin, tt.wantMax)
			}
		})
	}
}

func TestComputeDefaultPolicy(t *testing.T) {
	t.Parallel()
	// Default (unknown policy) should behave like exp_full_jitter
	rng := rand.New(rand.NewSource(42))
	got := Compute("unknown_policy", 5, 1000, 2, rng)
	if got < 0 || got > 20 {
		t.Errorf("Compute(unknown_policy) = %d, want between 0 and 20", got)
	}
}

func TestComputeNilRng(t *testing.T) {
	t.Parallel()
	// Should use default rng when nil is passed
	got := Compute("fixed", 5, 10, 0, nil)
	if got != 5 {
		t.Errorf("Compute with nil rng = %d, want 5", got)
	}
}

func TestComputeJitterVariation(t *testing.T) {
	t.Parallel()
	// Test that jitter policies produce different values with different seeds
	rng1 := rand.New(rand.NewSource(1))
	rng2 := rand.New(rand.NewSource(2))

	val1 := Compute("exp_full_jitter", 5, 1000, 5, rng1)
	val2 := Compute("exp_full_jitter", 5, 1000, 5, rng2)

	// With different seeds, we should get different values (very high probability)
	// Run multiple times to ensure we see variation
	different := false
	for i := range 10 {
		v1 := Compute("exp_full_jitter", 5, 1000, i, rng1)
		v2 := Compute("exp_full_jitter", 5, 1000, i, rng2)
		if v1 != v2 {
			different = true
			break
		}
	}

	if !different {
		t.Log("Warning: jitter did not produce different values (expected but not guaranteed)")
	}

	// At least verify they're in valid range
	if val1 < 0 || val1 > 160 {
		t.Errorf("val1 = %d, want between 0 and 160", val1)
	}
	if val2 < 0 || val2 > 160 {
		t.Errorf("val2 = %d, want between 0 and 160", val2)
	}
}

func TestMin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b int
		want int
	}{
		{1, 2, 1},
		{2, 1, 1},
		{5, 5, 5},
		{-1, 1, -1},
		{0, 10, 0},
	}

	for _, tt := range tests {
		got := min(tt.a, tt.b)
		if got != tt.want {
			t.Errorf("min(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestMax(t *testing.T) {
	t.Parallel()
	tests := []struct {
		a, b int
		want int
	}{
		{1, 2, 2},
		{2, 1, 2},
		{5, 5, 5},
		{-1, 1, 1},
		{0, 10, 10},
	}

	for _, tt := range tests {
		got := max(tt.a, tt.b)
		if got != tt.want {
			t.Errorf("max(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestComputeZeroMaxDelay(t *testing.T) {
	t.Parallel()
	// Edge case: when maxDelay calculation results in 0 or negative
	rng := rand.New(rand.NewSource(42))

	// With zero base and max, it defaults base to 1, so result should be 0 or 1
	got := Compute("exp_full_jitter", 0, 0, 0, rng)
	if got < 0 || got > 1 {
		t.Errorf("Compute with zero base and max = %d, want between 0 and 1", got)
	}
}

var jittered = []string{"exp_full_jitter", "exp_equal_jitter"}

// TestJitterOfTheProcessIsRandom: without a source of its own a caller gets
// another delay for the same inputs, so tasks that failed together spread out.
// One repeat proves nothing with a range this wide; 32 equal draws would.
func TestJitterOfTheProcessIsRandom(t *testing.T) {
	t.Parallel()
	for _, policy := range jittered {
		seen := map[int]bool{}
		for range 32 {
			seen[Compute(policy, 5, 1_000_000, 17, nil)] = true
		}
		if len(seen) == 1 {
			t.Errorf("%s: 32 calls with equal inputs gave the one delay %v", policy, seen)
		}
	}
}

// TestInjectedSourceIsDeterministic: equal sources give equal delays, so a
// test can pin them.
func TestInjectedSourceIsDeterministic(t *testing.T) {
	t.Parallel()
	for _, policy := range jittered {
		first, second := rand.New(rand.NewSource(7)), rand.New(rand.NewSource(7))
		for attempts := range 20 {
			a, b := Compute(policy, 5, 100_000, attempts, first), Compute(policy, 5, 100_000, attempts, second)
			if a != b {
				t.Errorf("%s after %d attempts: %d and %d from equal sources", policy, attempts, a, b)
			}
		}
	}
}

// TestJitterOfTheProcessIsSafeForConcurrentUse has its teeth in the race
// detector: every nack, claim and reaper of the process shares the source.
func TestJitterOfTheProcessIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for attempts := range 200 {
				for _, policy := range jittered {
					if got := Compute(policy, 5, 900, attempts, nil); got < 0 || got > 900 {
						t.Errorf("%s after %d attempts: %d, want 0 to 900", policy, attempts, got)
					}
				}
			}
		})
	}
	wg.Wait()
}

// TestDelayNeverLeavesItsBounds: a task may have any number of attempts, and
// 2^attempts leaves the range of an int, and then of a float, long before
// that. The delay stays at the maximum.
func TestDelayNeverLeavesItsBounds(t *testing.T) {
	t.Parallel()
	const base, maximum = 5, 900
	for _, attempts := range []int{0, 1, 7, 8, 61, 62, 63, 64, 1023, 1024, 1_000_000} {
		for _, policy := range append([]string{"fixed", "linear", "exponential", "unknown"}, jittered...) {
			if got := Compute(policy, base, maximum, attempts, nil); got < 0 || got > maximum {
				t.Errorf("%s after %d attempts: %d, want 0 to %d", policy, attempts, got, maximum)
			}
		}
		if got := Compute("exponential", base, maximum, attempts, nil); attempts >= 8 && got != maximum {
			t.Errorf("exponential after %d attempts: %d, want the maximum %d", attempts, got, maximum)
		}
		if got := Compute("exp_equal_jitter", base, maximum, attempts, nil); attempts >= 8 && got < maximum/2 {
			t.Errorf("exp_equal_jitter after %d attempts: %d, want at least half the maximum", attempts, got)
		}
	}
}

// The configuration has to accept the policies that Compute implements and
// refuse any other name, which Compute takes for exp_full_jitter.
func TestTheConfigurationKnowsThePolicies(t *testing.T) {
	t.Parallel()
	delays := func(policy string) (out [50]int) {
		rng := rand.New(rand.NewSource(1))
		for i := range out {
			out[i] = Compute(policy, 5, 900, 3, rng)
		}
		return out
	}
	accepted := func(policy string) bool {
		cfg := config.Config{Env: "dev", WorkerAudience: "codeq-worker", BackoffPolicy: policy}
		return cfg.Validate() == nil
	}
	const unknown = "unknown"
	for _, policy := range []string{"fixed", "linear", "exponential", "exp_equal_jitter", "exp_full_jitter"} {
		if !accepted(policy) {
			t.Errorf("the configuration refuses %s", policy)
		}
		if isDefault := delays(policy) == delays(unknown); isDefault != (policy == "exp_full_jitter") {
			t.Errorf("%s computes the delays of an unknown policy: %v", policy, isDefault)
		}
	}
	if accepted(unknown) {
		t.Error("the configuration accepts a policy that Compute does not know")
	}
}
