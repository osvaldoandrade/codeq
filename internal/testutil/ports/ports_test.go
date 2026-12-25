package ports

import (
	"net"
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

func TestFreeSaysWhenThereAreNotEnough(t *testing.T) {
	if got, err := Free(high - low + 1); err == nil {
		t.Fatalf("got %d ports out of a smaller range", len(got))
	}
}
