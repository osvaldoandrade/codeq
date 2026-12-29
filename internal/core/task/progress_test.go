package task

import (
	"errors"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestAProgressValueIsKeptWithoutBlanks(t *testing.T) {
	for reported, want := range map[string]string{
		"{ \"done\" : 3,\n \"total\": 10 }": `{"done":3,"total":10}`,
		" 0.5\n":                            `0.5`,
		`"half way"`:                        `"half way"`,
		`false`:                             `false`,
		`[null]`:                            `[null]`,
		`12345678901234567890`:              `12345678901234567890`,
	} {
		if got, err := ProgressValue([]byte(reported)); err != nil || string(got) != want {
			t.Errorf("%q is kept as %q (%v), want %q", reported, got, err, want)
		}
	}
}

func TestAProgressValueIsOneJSONValue(t *testing.T) {
	for reported, want := range map[string]error{
		``: errNoProgress, `null`: errNoProgress, " null ": errNoProgress,
		`  `: errInvalidProgress, `half way`: errInvalidProgress, `{"done":`: errInvalidProgress, `1 2`: errInvalidProgress, `{}{}`: errInvalidProgress,
	} {
		got, err := ProgressValue([]byte(reported))
		if err == nil || err.Error() != want.Error() || !errors.Is(err, domain.ErrInvalidRequest) || got != nil {
			t.Errorf("%q gives %q and %v, want %v", reported, got, err, want)
		}
	}
}

// The limit is on what the task keeps, so the blanks of a value do not count.
func TestAProgressValueHasALimit(t *testing.T) {
	text := func(n int) string { return `"` + strings.Repeat("x", n-2) + `"` }
	for name, reported := range map[string]string{
		"at the limit": text(MaxProgress),
		"with blanks":  "[" + strings.Repeat(" ", MaxProgress) + "1]",
	} {
		if _, err := ProgressValue([]byte(reported)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got, err := ProgressValue([]byte(text(MaxProgress + 1))); !errors.Is(err, domain.ErrPayloadTooLarge) || got != nil {
		t.Errorf("over the limit: %d bytes and %v, want %v", len(got), err, domain.ErrPayloadTooLarge)
	}
}
