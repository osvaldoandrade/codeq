package paging

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestSize(t *testing.T) {
	t.Parallel()
	for limit, want := range map[int]int{0: DefaultSize, 1: 1, 7: 7, MaxSize: MaxSize} {
		if got, err := Size(limit); err != nil || got != want {
			t.Errorf("a limit of %d: %d, %v; want %d", limit, got, err, want)
		}
	}
	for _, limit := range []int{-1, MaxSize + 1} {
		if _, err := Size(limit); !errors.Is(err, domain.ErrInvalidListLimit) {
			t.Errorf("a limit of %d: %v, want %v", limit, err, domain.ErrInvalidListLimit)
		}
	}
	// The message has the largest page in words of its own.
	if message := domain.ErrInvalidListLimit.Message; !strings.Contains(message, "1 to "+strconv.Itoa(MaxSize)+")") {
		t.Errorf("the message is %q, and a page has at most %d entries", message, MaxSize)
	}
}
