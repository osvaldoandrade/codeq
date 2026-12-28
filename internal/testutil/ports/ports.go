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
// test process gives out the ports of one that no other test process has.
const (
	low       = 20000
	high      = 30000
	blockSize = 100
	blocks    = (high - low) / blockSize
)

var (
	mu sync.Mutex
	// own is the block of this process, from its first use to the end of the
	// process.
	own block
	// next is where the search in the block goes on.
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
// server listens again. The block is searched in order, so a port comes up again
// only after all others.
func Free(n int) ([]int, error) {
	mu.Lock()
	defer mu.Unlock()
	if err := needBlock(); err != nil {
		return nil, err
	}
	var out []int
	for tries := 1; len(out) < n && tries < blockSize; tries++ {
		if port := candidate(); unused(port) {
			out = append(out, port)
		}
	}
	if len(out) < n {
		return nil, fmt.Errorf("found only %d of %d free ports in %d-%d", len(out), n, own.first+1, own.first+blockSize-1)
	}
	return out, nil
}

// Row returns the first of n ports that follow each other, each of them free as Free
// says. It is for a server that listens on a port and on the ones after it.
func Row(n int) (int, error) {
	mu.Lock()
	defer mu.Unlock()
	if err := needBlock(); err != nil {
		return 0, err
	}
	first, length := 0, 0
	for range 2 * blockSize {
		switch port := candidate(); {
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
	return 0, fmt.Errorf("found no %d free ports in a row in %d-%d", n, own.first+1, own.first+blockSize-1)
}

// needBlock sees to it that this process has a block.
func needBlock() (err error) {
	if own.guard == nil {
		// Test binaries run side by side with neighboring process IDs.
		own, err = takeBlock(os.Getpid())
	}
	return err
}

// candidate returns the port of the block that comes next.
func candidate() int {
	port := own.first + 1 + next%(blockSize-1)
	next++
	return port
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
