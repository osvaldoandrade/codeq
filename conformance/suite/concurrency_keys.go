package suite

import (
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// StoreSizes are the two stores a server can have: with one shard and with several.
var StoreSizes = map[string]int{"one shard": 1, "four shards": 4}

// RequireSame compares tasks without their order.
func RequireSame(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("%s: %v, want %v", what, got, want)
	}
}

// WithProducerStream gives a server a producer stream and returns its address.
func WithProducerStream(t *testing.T) (string, func(*node.Settings)) {
	t.Helper()
	addr := node.Addresses(t, 1)[0]
	return addr, func(cfg *node.Settings) { cfg.ProducerStreamAddr = addr }
}

// ProducerOn returns a producer client for the producer streams at addrs.
func ProducerOn(t *testing.T, addrs ...string) *producerclient.Client {
	t.Helper()
	client, err := producerclient.New(producerclient.Config{Addr: strings.Join(addrs, ","), Token: "dev-token", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}
