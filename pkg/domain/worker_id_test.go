package domain

import (
	"strings"
	"testing"
)

func TestValidWorkerID(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]bool{
		"w":                              true,
		"renderer-7f9c4d5b6-x2x9k":       true,
		"auth0|5f7c8ec7c33c6c004bbafe82": true,
		"system:serviceaccount:acme:app": true,
		"host 7, slot 2":                 true,
		"~":                              true,
		strings.Repeat("w", 255):         true,
		strings.Repeat("w", 256):         false,
		"":                               false,
		" ":                              false,
		" w":                             false,
		"w ":                             false,
		"w\t1":                           false,
		"w\n1":                           false,
		"w\x00":                          false,
		"w\x7f":                          false,
		"wörker":                         false,
		"\xff":                           false,
	} {
		if got := ValidWorkerID(id); got != want {
			t.Errorf("ValidWorkerID(%q) = %t, want %t", id, got, want)
		}
	}
}
