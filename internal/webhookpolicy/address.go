package webhookpolicy

import "net/netip"

// nonPublicRange is a block of addresses that cannot be reached over the
// public internet, with the name a refusal gives it.
type nonPublicRange struct {
	prefix netip.Prefix
	kind   string
}

// v4 is the IPv4 prefix of the given length whose address starts with head
// and is zero after it.
func v4(bits int, head ...byte) netip.Prefix {
	var addr [4]byte
	copy(addr[:], head)
	return netip.PrefixFrom(netip.AddrFrom4(addr), bits)
}

// v6 is the IPv6 prefix of the given length whose address starts with head
// and is zero after it.
func v6(bits int, head ...byte) netip.Prefix {
	var addr [16]byte
	copy(addr[:], head)
	return netip.PrefixFrom(netip.AddrFrom16(addr), bits)
}

// The kinds of range a refusal names.
const (
	kindUnspecified = "unspecified"
	kindLoopback    = "loopback"
	kindPrivate     = "private"
	kindSharedNAT   = "carrier-grade NAT"
	kindLinkLocal   = "link-local"
	kindUniqueLocal = "unique-local"
	kindLocalUse    = "local-use"
)

// nonPublicRanges are the addresses a destination may not have while
// private networks are denied.
var nonPublicRanges = []nonPublicRange{
	{v4(8), kindUnspecified},                                    // 0.0.0.0/8, RFC 1122 "this network"
	{v6(128), kindUnspecified},                                  // ::
	{v4(8, 127), kindLoopback},                                  // 127.0.0.0/8, RFC 1122
	{netip.PrefixFrom(netip.IPv6Loopback(), 128), kindLoopback}, // ::1
	{v4(8, 10), kindPrivate},                                    // 10.0.0.0/8, RFC 1918
	{v4(12, 172, 16), kindPrivate},                              // 172.16.0.0/12, RFC 1918
	{v4(16, 192, 168), kindPrivate},                             // 192.168.0.0/16, RFC 1918
	{v4(10, 100, 64), kindSharedNAT},                            // 100.64.0.0/10, RFC 6598
	{v4(16, 169, 254), kindLinkLocal},                           // 169.254.0.0/16, RFC 3927
	{v6(10, 0xfe, 0x80), kindLinkLocal},                         // fe80::/10, RFC 4291
	{v6(7, 0xfc), kindUniqueLocal},                              // fc00::/7, RFC 4193
	{v6(48, 0x00, 0x64, 0xff, 0x9b, 0x00, 0x01), kindLocalUse},  // 64:ff9b:1::/48, RFC 8215
}

// nat64 is the well-known prefix that carries an IPv4 address inside an IPv6
// one (RFC 6052). On an IPv6-only network every IPv4 destination is reached
// through it, a private one included, so the address inside is what counts.
var nat64 = v6(96, 0x00, 0x64, 0xff, 0x9b)

// nonPublic reports whether addr lies in a range that is not public, and
// names the kind of range. addr is canonical (canonicalAddr).
func nonPublic(addr netip.Addr) (string, bool) {
	if nat64.Contains(addr) {
		b := addr.As16()
		addr = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	for _, r := range nonPublicRanges {
		if r.prefix.Contains(addr) {
			return r.kind, true
		}
	}
	return "", false
}
