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
// (from 32768 on Linux and from 49152 on macOS). It is cut into blocks, and a
// test process gives out the ports of blocks that no other test process has.
const (
	low       = 20000
	high      = 30000
	blockSize = 100
	blocks    = (high - low) / blockSize
	// usable is how many ports of a block a process gives out. The first one is the
	// guard.
	usable = blockSize - 1
	// most is how many blocks a process takes, so that there are some for the others.
	most = blocks / 10
)

var (
	mu sync.Mutex
	// own has the blocks of this process, each from its first use to the end of the
	// process.
	own []block
	// next is where the search in these blocks goes on.
	next int
)

// block is a part of the range. Whoever listens on its first port has it, so it
// is free again when the process that had it is gone, however that ended.
type block struct {
	first int
	guard net.Listener
}

// takeBlock takes the first block from start on that nobody has.
func takeBlock(start int) (block, error) {
	for i := range blocks {
		first := low + (start+i)%blocks*blockSize
		if guard, err := net.Listen("tcp", loopback(first)); err == nil {
			return block{first, guard}, nil
		}
	}
	return block{}, fmt.Errorf("other processes have all %d blocks of ports in %d-%d", blocks, low, high)
}

func loopback(port int) string { return "127.0.0.1:" + strconv.Itoa(port) }

// Free returns n ports nothing listens on. No client socket of this machine
// can land on them, and no other test process gets them, so a server that is
// down keeps its port in practice: a port the kernel chose can be gone before the
// server listens again. A port comes up again only after all others that this process
// can have.
func Free(n int) ([]int, error) {
	mu.Lock()
	defer mu.Unlock()
	var out []int
	for tries := 0; len(out) < n && tries < usable; tries++ {
		port, err := candidate()
		if err != nil {
			return nil, err
		}
		if unused(port) {
			out = append(out, port)
		}
	}
	if len(out) < n {
		return nil, fmt.Errorf("found only %d of %d free ports in %d tries", len(out), n, usable)
	}
	return out, nil
}

// Row returns the first of n ports that follow each other, each of them free as Free
// says. It is for a server that listens on a port and on the ones after it.
func Row(n int) (int, error) {
	mu.Lock()
	defer mu.Unlock()
	first, length := 0, 0
	for range 2 * usable {
		port, err := candidate()
		if err != nil {
			return 0, err
		}
		switch {
		case !unused(port):
			length = 0
		case length > 0 && port == first+length:
			length++
		default:
			first, length = port, 1
		}
		if length == n {
			return first, nil
		}
	}
	return 0, fmt.Errorf("found no %d free ports in a row in %d tries", n, 2*usable)
}

// candidate returns the port that comes next. A process that has given out all ports of
// its blocks takes another one. Tests that run side by side can need a hundred ports in ten
// seconds, and a server of one of them can be down for longer than that.
func candidate() (int, error) {
	if next == len(own)*usable && len(own) < most {
		// Test binaries run side by side with neighboring process IDs.
		more, err := takeBlock(os.Getpid())
		if err == nil {
			own = append(own, more)
		} else if len(own) == 0 {
			return 0, err
		}
	}
	at := next % (len(own) * usable)
	next = at + 1
	return own[at/usable].first + 1 + at%usable, nil
}

// unused reports whether a server can listen on the port, on every interface as
// well as on loopback. On macOS the one succeeds while another process does the
// other.
func unused(port int) bool {
	for _, address := range []string{":" + strconv.Itoa(port), loopback(port)} {
		l, err := net.Listen("tcp", address)
		if err != nil {
			return false
		}
		_ = l.Close()
	}
	return true
}
