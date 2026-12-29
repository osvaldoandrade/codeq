package callback

import "testing"

// TestLanes: deliveries share a lane when one tenant sends them to one server.
func TestLanes(t *testing.T) {
	t.Parallel()
	lane := func(tenant, webhook string) Lane { return Delivery{TenantID: tenant, Webhook: webhook}.Lane() }
	first := lane("acme", "https://receiver.example/a?token=1")
	if again := lane("acme", "https://user:pw@RECEIVER.example:443/b"); again != first {
		t.Errorf("two webhooks of one server have the lanes %+v and %+v", first, again)
	}
	if len(first.Destination) != 2*destinationBytes || first.TenantID != "acme" {
		t.Errorf("the lane is %+v", first)
	}
	if other := lane("acme", "https://receiver.example:8443/a?token=1"); other == first {
		t.Error("another port has the same lane")
	}
	if other := lane("umbrella", "https://receiver.example/a?token=1"); other == first || other.Destination != first.Destination {
		t.Errorf("another tenant has the lane %+v, want another one with the destination of %+v", other, first)
	}
	if nowhere := lane("acme", "/only/a/path"); len(nowhere.Destination) != 2*destinationBytes {
		t.Errorf("a webhook without a host has the lane %+v", nowhere)
	}
}
