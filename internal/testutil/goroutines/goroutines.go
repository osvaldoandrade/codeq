// Package goroutines counts the goroutines of a test process.
package goroutines

import "runtime"

// Count returns how many goroutines the process has.
//
// runtime.NumGoroutine counts too many while the garbage collector frees the stacks of
// goroutines that have ended: a thousand too many after a test that has ended a thousand.
// So Count lets a collection run to its end first.
func Count() int {
	runtime.GC()
	return runtime.NumGoroutine()
}
