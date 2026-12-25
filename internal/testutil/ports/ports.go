// Package ports finds TCP ports for servers whose address a test has to know
// before they listen, or while they are down.
package ports

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
)

// The range lies below the one the kernel hands out to outgoing connections
// (from 32768 on Linux and from 49152 on macOS).
const (
	low  = 20000
	high = 30000
)

var (
	mu sync.Mutex
	// next is where the search goes on. Test binaries run side by side with
	// neighboring process IDs; the factor starts them far apart.
	next = os.Getpid() * 509
)

// Free returns n ports nothing listens on. No client socket of this machine
// can land on them, so a server that is down keeps its port in practice: a
// port the kernel chose can be gone before the server listens again. The
// range is searched in order, so a port comes up again only after all others.
func Free(n int) ([]int, error) {
	mu.Lock()
	defer mu.Unlock()
	var out []int
	for tries := 0; len(out) < n && tries < high-low; tries++ {
		port := low + next%(high-low)
		next++
		// On every interface: a port that is free on loopback can still be
		// taken on another one, and some servers bind ":port".
		l, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			continue
		}
		_ = l.Close()
		out = append(out, port)
	}
	if len(out) < n {
		return nil, fmt.Errorf("found only %d of %d free ports in %d-%d", len(out), n, low, high)
	}
	return out, nil
}
