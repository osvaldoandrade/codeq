package producerclient

import (
	"math"
	"testing"
)

func TestWireInt32SaturatesInsteadOfWrapping(t *testing.T) {
	t.Parallel()
	tests := map[int]int32{0: 0, 42: 42, -7: -7, math.MaxInt32: math.MaxInt32, math.MinInt32: math.MinInt32}
	if math.MaxInt > math.MaxInt32 {
		tests[math.MaxInt] = math.MaxInt32
		tests[math.MinInt] = math.MinInt32
		tests[math.MaxInt32+1] = math.MaxInt32
	}
	for input, want := range tests {
		if got := wireInt32(input); got != want {
			t.Errorf("wireInt32(%d) = %d, want %d", input, got, want)
		}
	}
}
