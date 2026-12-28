package ports

import (
	"net"
	"os"
	"strconv"
	"testing"
)

func TestFreeReturnsPortsAServerCanUse(t *testing.T) {
	seen := map[int]bool{}
	for range 5 {
		got, err := Free(3)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 {
			t.Fatalf("got %v, want three ports", got)
		}
		for _, port := range got {
			if port < low || port >= high {
				t.Errorf("port %d is outside %d-%d", port, low, high)
			}
			if seen[port] {
				t.Errorf("port %d was given out twice", port)
			}
			seen[port] = true
			l, err := net.Listen("tcp", ":"+strconv.Itoa(port))
			if err != nil {
				t.Errorf("port %d is not free: %v", port, err)
				continue
			}
			_ = l.Close()
		}
	}
}

func TestFreePassesOverAPortInUse(t *testing.T) {
	for name, host := range map[string]string{"on loopback": "127.0.0.1", "on every interface": ""} {
		t.Run(name, func(t *testing.T) {
			got, err := Free(1)
			if err != nil {
				t.Fatal(err)
			}
			l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(got[0])))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			// Every port of the block comes by.
			for range blockSize {
				again, err := Free(1)
				if err != nil {
					t.Fatal(err)
				}
				if again[0] == got[0] {
					t.Fatalf("port %d was given out while a server listens on it", got[0])
				}
			}
		})
	}
}

// Two processes that look for a block in the same place get different ones.
func TestABlockHasOneOwner(t *testing.T) {
	start := os.Getpid() + blocks/2
	first, err := takeBlock(start)
	if err != nil {
		t.Fatal(err)
	}
	defer first.guard.Close()
	second, err := takeBlock(start)
	if err != nil {
		t.Fatal(err)
	}
	defer second.guard.Close()
	if first.first == second.first {
		t.Fatalf("both have the block from %d on", first.first)
	}
}

func TestFreeSaysWhenThereAreNotEnough(t *testing.T) {
	if got, err := Free(blockSize); err == nil {
		t.Fatalf("got %d ports out of a smaller block", len(got))
	}
}
