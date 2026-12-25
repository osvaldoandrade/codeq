// Package webhookpolicy is the outbound policy for the URLs clients ask the
// server to call: the webhook of a task or a schedule and the callback URL
// of a subscription. One Policy answers both questions the server has about
// such a URL: may a client register it (Check, when a task, a schedule or a
// subscription is created), and may the server connect to what it resolves
// to (DialControl, when the call is made).
//
// A destination passes when
//
//   - its scheme is one of the allowed schemes, and
//   - the allowed hosts, when there are any, name its host, and
//   - private networks are not denied, or the allowed hosts name its host,
//     or its address is public.
//
// Naming a host is how an operator vouches for it: a named host is allowed
// whatever address it has, which is how internal receivers stay reachable
// while private networks are denied for everyone else.
package webhookpolicy

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"syscall"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Schemes a destination can use at all: the callback client speaks HTTP.
const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

// Config is the policy as configuration states it.
type Config struct {
	// AllowedSchemes lists the schemes a destination may use, among http
	// and https. Empty allows both.
	AllowedSchemes []string
	// AllowedHosts, when not empty, lists the only hosts a destination may
	// name: an exact host or IP address, or "*.suffix" for every host
	// under a domain. Empty allows any host.
	AllowedHosts []string
	// DenyPrivateNetworks refuses a destination that AllowedHosts does not
	// name when it is, or resolves to, a loopback, private, link-local,
	// unique-local, carrier-grade NAT or unspecified address.
	DenyPrivateNetworks bool
}

// Policy is a validated Config. The zero Policy and a nil *Policy allow any
// http or https destination, which is what the server did before it had a
// policy.
type Policy struct {
	schemes     map[string]struct{}
	hosts       map[string]struct{}
	suffixes    []string
	denyPrivate bool
}

// New validates cfg. It fails on a scheme the callback client cannot speak
// and on a host entry that could never match, so a typing mistake stops the
// server at startup instead of silently allowing or refusing everything.
func New(cfg Config) (*Policy, error) {
	p := &Policy{
		schemes:     make(map[string]struct{}, len(cfg.AllowedSchemes)),
		hosts:       make(map[string]struct{}, len(cfg.AllowedHosts)),
		denyPrivate: cfg.DenyPrivateNetworks,
	}
	for _, raw := range cfg.AllowedSchemes {
		scheme := strings.ToLower(strings.TrimSpace(raw))
		if scheme != schemeHTTP && scheme != schemeHTTPS {
			return nil, fmt.Errorf("allowedSchemes: %q is not supported (use http, https)", raw)
		}
		p.schemes[scheme] = struct{}{}
	}
	for _, raw := range cfg.AllowedHosts {
		if err := p.addHost(raw); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// addHost records one allowedHosts entry: "*.suffix", an IP address or an
// exact host name.
func (p *Policy) addHost(raw string) error {
	entry := strings.ToLower(strings.TrimSpace(raw))
	if suffix, wildcard := strings.CutPrefix(entry, "*"); wildcard {
		if !strings.HasPrefix(suffix, ".") || !validHostName(suffix[1:]) {
			return fmt.Errorf("allowedHosts: %q is not a \"*.suffix\" pattern", raw)
		}
		p.suffixes = append(p.suffixes, suffix)
		return nil
	}
	if addr, err := netip.ParseAddr(strings.Trim(entry, "[]")); err == nil {
		p.hosts[canonicalAddr(addr).String()] = struct{}{}
		return nil
	}
	if !validHostName(entry) {
		return fmt.Errorf("allowedHosts: %q is not a host name, an IP address or a \"*.suffix\" pattern (no scheme, port or path)", raw)
	}
	p.hosts[entry] = struct{}{}
	return nil
}

// validHostName accepts dot-separated labels of letters, digits, hyphens and
// underscores. It is a typing check on configuration, not a DNS validator.
func validHostName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
			return false
		}
	}
	return true
}

// Reason says which rule refused a destination.
type Reason string

// The rules a destination can fail.
const (
	// ReasonURL: not an absolute URL with a host.
	ReasonURL Reason = "invalid_url"
	// ReasonScheme: the scheme is not an allowed one.
	ReasonScheme Reason = "scheme_not_allowed"
	// ReasonHost: allowed hosts are configured and none names the host.
	ReasonHost Reason = "host_not_allowed"
	// ReasonAddress: private networks are denied and the address is not
	// public.
	ReasonAddress Reason = "address_not_public"
)

// DeniedError reports a destination the policy refuses. Its text names the
// rule and the scheme, host or address it applied to, never the path or the
// query of the URL, which may carry a secret of the client.
type DeniedError struct {
	Reason Reason
	Detail string
}

func (e *DeniedError) Error() string { return "destination not allowed: " + e.Detail }

// Unwrap gives the error the code domain.ErrInvalidRequest, with its own
// text as the message.
func (e *DeniedError) Unwrap() error { return domain.ErrInvalidRequest.Withf("%s", e.Error()) }

// IsDenied reports whether err is, or wraps, a refusal by a policy.
func IsDenied(err error) bool {
	var denied *DeniedError
	return errors.As(err, &denied)
}

func deny(reason Reason, format string, args ...any) error {
	return &DeniedError{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// Check reports whether a client may register rawURL as a destination. It
// applies everything that can be decided from the URL: the scheme, the
// allowed hosts and, when private networks are denied, a host written as an
// IP address. A host name that only resolves to a private address passes
// here and is refused by DialControl when the call is made.
func (p *Policy) Check(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return deny(ReasonURL, "not an absolute http(s) URL")
	}
	return p.CheckURL(u)
}

// CheckURL is Check for a parsed URL.
func (p *Policy) CheckURL(u *url.URL) error {
	if u == nil {
		return deny(ReasonURL, "not an absolute http(s) URL")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || (scheme != schemeHTTP && scheme != schemeHTTPS) {
		return deny(ReasonURL, "not an absolute http(s) URL")
	}
	if !p.schemeAllowed(scheme) {
		return deny(ReasonScheme, "scheme %q is not in webhooks.allowedSchemes", scheme)
	}
	addr, isAddr := hostAddr(host)
	if isAddr {
		host = addr.String()
	}
	if p.restrictsHosts() {
		if !p.names(host) {
			return deny(ReasonHost, "host %q is not in webhooks.allowedHosts", host)
		}
		return nil
	}
	if isAddr {
		return p.checkAddr(addr)
	}
	return nil
}

func (p *Policy) schemeAllowed(scheme string) bool {
	if p == nil || len(p.schemes) == 0 {
		return true
	}
	_, ok := p.schemes[scheme]
	return ok
}

// restrictsHosts reports whether allowed hosts are configured.
func (p *Policy) restrictsHosts() bool {
	return p != nil && len(p.hosts)+len(p.suffixes) > 0
}

// names reports whether the allowed hosts name host, exactly or by suffix.
// "*.example.com" names every host under example.com, not example.com.
func (p *Policy) names(host string) bool {
	if _, ok := p.hosts[host]; ok {
		return true
	}
	for _, suffix := range p.suffixes {
		if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// guardsAddresses reports whether an address the server connects to must be
// public. With allowed hosts configured every destination is a named one,
// so the list alone decides.
func (p *Policy) guardsAddresses() bool {
	return p != nil && p.denyPrivate && !p.restrictsHosts()
}

func (p *Policy) checkAddr(addr netip.Addr) error {
	if !p.guardsAddresses() {
		return nil
	}
	if kind, private := nonPublic(addr); private {
		return deny(ReasonAddress, "%s is a %s address (webhooks.denyPrivateNetworks)", addr, kind)
	}
	return nil
}

// DialControl is the Control hook of the dialer that connects to a
// destination. It runs after the host name was resolved, with the address
// the connection is about to be made to, and refuses a non-public one when
// private networks are denied. Checking here, and not when the URL is
// registered, is what holds whatever the name resolves to at the time of
// the call.
func (p *Policy) DialControl(_, address string, _ syscall.RawConn) error {
	if !p.guardsAddresses() {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return deny(ReasonAddress, "cannot tell the address of %q", address)
	}
	addr, isAddr := hostAddr(host)
	if !isAddr {
		return deny(ReasonAddress, "cannot tell the address of %q", address)
	}
	return p.checkAddr(addr)
}

// hostAddr parses host as an IP address, in the form the checks compare.
func hostAddr(host string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return canonicalAddr(addr), true
}

// canonicalAddr drops what makes two spellings of one address differ: the
// IPv4-in-IPv6 mapping and the zone.
func canonicalAddr(addr netip.Addr) netip.Addr {
	return addr.Unmap().WithZone("")
}
