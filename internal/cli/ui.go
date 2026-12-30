package cli

import (
	"strings"

	"github.com/fatih/color"
)

// ui are the colors of the output. A terminal shows them, and a file or a pipe gets the
// text alone.
type ui struct {
	title func(a ...any) string
	ok    func(a ...any) string
	info  func(a ...any) string
	warn  func(a ...any) string
	err   func(a ...any) string
}

func newUI() *ui {
	return &ui{
		title: color.New(color.FgHiCyan, color.Bold).SprintFunc(),
		ok:    color.New(color.FgGreen, color.Bold).SprintFunc(),
		info:  color.New(color.FgCyan).SprintFunc(),
		warn:  color.New(color.FgYellow).SprintFunc(),
		err:   color.New(color.FgRed, color.Bold).SprintFunc(),
	}
}

// unset is what a setting shows that has no value.
const unset = "<unset>"

// hidden stands in the place of a secret that is not shown.
const hidden = "****"

// maskToken returns enough of a secret to tell it from another one.
func maskToken(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return unset
	}
	if len(v) <= 8 {
		return hidden
	}
	return v[:4] + "..." + v[len(v)-4:]
}
