//go:build ignore

// Says how long a sync takes on a disk, with nothing else going on:
//
//	go run syncprobe.go <name of the disk> <directory>
//
// It writes 4 KiB and calls fdatasync, a thousand times to the end of a file
// that grows, and a thousand times into a file that has its size already. The
// first is what a new log file of the store costs, the second what one costs
// that is used again.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

func main() {
	name, dir := os.Args[1], os.Args[2]
	const n = 1000
	block := make([]byte, 4096)
	for i := range block {
		block[i] = byte(i)
	}
	path := filepath.Join(dir, "syncprobe.tmp")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		panic(err)
	}
	defer os.Remove(path)
	measure := func(what string, offset func(i int) int64) {
		took := make([]time.Duration, n)
		for i := range took {
			if _, err := f.WriteAt(block, offset(i)); err != nil {
				panic(err)
			}
			start := time.Now()
			if err := syscall.Fdatasync(int(f.Fd())); err != nil {
				panic(err)
			}
			took[i] = time.Since(start)
		}
		slices.Sort(took)
		us := func(p int) int64 { return took[n*p/100].Microseconds() }
		fmt.Printf("SYNCPROBE disk=%s file=%s n=%d p10=%d p25=%d p50=%d p75=%d p90=%d us\n", name, what, n, us(10), us(25), us(50), us(75), us(90))
	}
	measure("grows", func(i int) int64 { return int64(i) * 4096 })
	if err := f.Sync(); err != nil {
		panic(err)
	}
	measure("in-place", func(i int) int64 { return int64(i) * 4096 })
}
