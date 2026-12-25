package webhookpolicy

import (
	"strings"
	"testing"
)

// TestNonPublicRangesAreTheDocumentedBlocks pins the table to the blocks its
// comments name: a typing mistake in a prefix would silently open or close
// a range.
func TestNonPublicRangesAreTheDocumentedBlocks(t *testing.T) {
	t.Parallel()
	want := []string{
		"0.0.0.0/8 unspecified", "::/128 unspecified",
		"127.0.0.0/8 loopback", "::1/128 loopback",
		"10.0.0.0/8 private", "172.16.0.0/12 private", "192.168.0.0/16 private",
		"100.64.0.0/10 carrier-grade NAT",
		"169.254.0.0/16 link-local", "fe80::/10 link-local",
		"fc00::/7 unique-local",
		"64:ff9b:1::/48 local-use",
	}
	got := make([]string, len(nonPublicRanges))
	for i, r := range nonPublicRanges {
		if !r.prefix.IsValid() || r.prefix != r.prefix.Masked() {
			t.Errorf("range %d (%s) is not a valid, masked prefix", i, r.prefix)
		}
		got[i] = r.prefix.String() + " " + r.kind
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ranges:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if nat64.String() != "64:ff9b::/96" {
		t.Fatalf("nat64 = %s", nat64)
	}
}
