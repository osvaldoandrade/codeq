package producerclient

import "math"

// wireInt32 narrows value to the int32 the protocol carries, saturating at
// the int32 bounds instead of wrapping around.
func wireInt32(value int) int32 {
	if value > math.MaxInt32 {
		return math.MaxInt32
	}
	if value < math.MinInt32 {
		return math.MinInt32
	}
	return int32(value) // #nosec G115 -- explicit MinInt32/MaxInt32 bounds are checked above.
}
