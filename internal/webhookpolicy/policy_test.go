package webhookpolicy

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func mustPolicy(t *testing.T, cfg Config) *Policy {
	t.Helper()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New(%+v): %v", cfg, err)
	}
	return p
}

// reasonOf returns the rule that refused err, or "" when err is not a
// refusal (nil included).
func reasonOf(err error) Reason {
	var denied *DeniedError
	if errors.As(err, &denied) {
		return denied.Reason
	}
	return ""
}

func TestNewRejectsSettingsThatCouldNeverWork(t *testing.T) {
	t.Parallel()
	bad := map[string]Config{
		"a scheme the client cannot speak": {AllowedSchemes: []string{"https", "ftp"}},
		"an empty scheme":                  {AllowedSchemes: []string{""}},
		"an empty host":                    {AllowedHosts: []string{""}},
		"a URL as host":                    {AllowedHosts: []string{"https://example.com"}},
		"a host with a port":               {AllowedHosts: []string{"example.com:8443"}},
		"a host with a path":               {AllowedHosts: []string{"example.com/hook"}},
		"a host with a space":              {AllowedHosts: []string{"exam ple.com"}},
		"a bare wildcard":                  {AllowedHosts: []string{"*"}},
		"a wildcard without a suffix":      {AllowedHosts: []string{"*."}},
		"a wildcard without a dot":         {AllowedHosts: []string{"*example.com"}},
		"a wildcard in the middle":         {AllowedHosts: []string{"a.*.example.com"}},
		"an empty label":                   {AllowedHosts: []string{"a..example.com"}},
		"a leading dot":                    {AllowedHosts: []string{".example.com"}},
		"an over-long name":                {AllowedHosts: []string{strings.Repeat("a", 254)}},
	}
	for name, cfg := range bad {
		if p, err := New(cfg); err == nil || p != nil {
			t.Errorf("%s: New accepted %+v", name, cfg)
		}
	}
	good := Config{
		AllowedSchemes: []string{" HTTPS ", "http"},
		AllowedHosts:   []string{"Example.COM", " hooks.example.org ", "*.svc.cluster.local", "10.0.0.5", "[::1]", "fd00::5", "build_agent.internal"},
	}
	if _, err := New(good); err != nil {
		t.Fatalf("New refused a valid configuration: %v", err)
	}
}

func TestCheckWithoutRestrictionsRequiresAnAbsoluteHTTPURL(t *testing.T) {
	t.Parallel()
	for _, p := range []*Policy{nil, {}, mustPolicy(t, Config{})} {
		for _, ok := range []string{
			"http://example.com", "https://example.com/hook?x=1", "HTTPS://Example.com:8443/",
			"http://127.0.0.1:8080/hook", "http://10.0.0.5/", "http://[::1]/", "http://localhost/", "http://169.254.169.254/latest",
		} {
			if err := p.Check(ok); err != nil {
				t.Errorf("Check(%q) = %v, want it allowed", ok, err)
			}
		}
		for _, bad := range []string{"", "not-a-url", "ftp://example.com", "file:///etc/passwd", "http://", "http:///path", "//example.com/x", "example.com/hook", "http://%zz/", "gopher://example.com"} {
			if err := p.Check(bad); reasonOf(err) != ReasonURL {
				t.Errorf("Check(%q) = %v, want an invalid_url refusal", bad, err)
			}
		}
	}
	if err := (&Policy{}).CheckURL(nil); reasonOf(err) != ReasonURL {
		t.Errorf("CheckURL(nil) = %v", err)
	}
}

func TestCheckAllowedSchemes(t *testing.T) {
	t.Parallel()
	p := mustPolicy(t, Config{AllowedSchemes: []string{"https"}})
	if err := p.Check("https://example.com/hook"); err != nil {
		t.Fatalf("https refused: %v", err)
	}
	for _, raw := range []string{"http://example.com/hook", "HTTP://example.com/"} {
		if err := p.Check(raw); reasonOf(err) != ReasonScheme {
			t.Errorf("Check(%q) = %v, want a scheme_not_allowed refusal", raw, err)
		}
	}
}

func TestCheckAllowedHosts(t *testing.T) {
	t.Parallel()
	p := mustPolicy(t, Config{
		AllowedHosts:        []string{"hooks.example.com", "*.svc.cluster.local", "10.0.0.5", "[fd00::5]"},
		DenyPrivateNetworks: true,
	})
	allowed := []string{
		"https://hooks.example.com/a", "https://HOOKS.Example.com:8443/a", "https://hooks.example.com./a",
		"http://receiver.ns.svc.cluster.local/hook", "http://a.b.c.svc.cluster.local:9000/",
		// A named host is allowed whatever its address: this is how internal
		// receivers stay reachable while private networks are denied.
		"http://10.0.0.5/hook", "http://[fd00::5]:8080/hook", "http://[::ffff:10.0.0.5]/hook",
	}
	for _, raw := range allowed {
		if err := p.Check(raw); err != nil {
			t.Errorf("Check(%q) = %v, want it allowed", raw, err)
		}
	}
	refused := []string{
		"https://example.com/", "https://evil-hooks.example.com/", "https://hooks.example.com.evil.test/",
		"http://svc.cluster.local/", // the suffix names hosts under the domain, not the domain
		"http://xsvc.cluster.local/",
		"http://10.0.0.6/", "http://8.8.8.8/", "http://[fd00::6]/", "http://localhost/",
	}
	for _, raw := range refused {
		if err := p.Check(raw); reasonOf(err) != ReasonHost {
			t.Errorf("Check(%q) = %v, want a host_not_allowed refusal", raw, err)
		}
	}
}

// TestCheckDeniesNonPublicAddresses covers every range the policy refuses,
// in each spelling an address can take in a URL, and the public addresses
// right next to those ranges.
func TestCheckDeniesNonPublicAddresses(t *testing.T) {
	t.Parallel()
	p := mustPolicy(t, Config{DenyPrivateNetworks: true})
	refused := []string{
		"127.0.0.1", "127.255.255.254", "[::1]", // loopback
		"10.0.0.1", "10.255.255.255", "172.16.0.1", "172.31.255.255", "192.168.0.1", "192.168.255.255", // RFC 1918
		"169.254.169.254", "169.254.0.1", "[fe80::1]", "[febf::1]", "[fe80::1%25eth0]", // link-local
		"[fc00::1]", "[fd00:ec2::254]", "[fdff:ffff::1]", // unique-local
		"100.64.0.1", "100.127.255.255", // carrier-grade NAT
		"0.0.0.0", "0.1.2.3", "[::]", // unspecified
		"[::ffff:127.0.0.1]", "[::ffff:10.0.0.1]", "[::ffff:169.254.169.254]", // IPv4 in IPv6
		"[64:ff9b::a00:1]", "[64:ff9b::7f00:1]", "[64:ff9b::a9fe:a9fe]", "[64:ff9b:1::1]", // IPv4 behind NAT64
	}
	for _, host := range refused {
		raw := "http://" + host + ":8080/hook"
		if err := p.Check(raw); reasonOf(err) != ReasonAddress {
			t.Errorf("Check(%q) = %v, want an address_not_public refusal", raw, err)
		}
	}
	public := []string{
		"8.8.8.8", "1.1.1.1", "9.255.255.255", "11.0.0.0", "172.15.255.255", "172.32.0.0", "192.167.255.255", "192.169.0.0",
		"169.253.255.255", "169.255.0.0", "100.63.255.255", "100.128.0.0", "126.255.255.255", "128.0.0.0", "1.0.0.0",
		"[2001:4860:4860::8888]", "[fbff::1]", "[fe00::1]", "[fe7f::1]", "[fec0::1]", "[::2]",
		"[64:ff9b::808:808]", "[64:ff9b:2::1]", "[::ffff:8.8.8.8]",
	}
	for _, host := range public {
		raw := "https://" + host + "/hook"
		if err := p.Check(raw); err != nil {
			t.Errorf("Check(%q) = %v, want it allowed", raw, err)
		}
	}
	// A name is not an address: what it resolves to is decided at the
	// connection (DialControl), not when the URL is registered.
	for _, raw := range []string{"http://localhost/", "http://internal.example/", "http://2130706433/", "http://127.1/"} {
		if err := p.Check(raw); err != nil {
			t.Errorf("Check(%q) = %v, want a host name to pass the URL check", raw, err)
		}
	}
}

func TestDialControlRefusesNonPublicAddressesOnlyWhenDenied(t *testing.T) {
	t.Parallel()
	guarded := mustPolicy(t, Config{DenyPrivateNetworks: true})
	for _, address := range []string{
		"127.0.0.1:80", "[::1]:443", "10.1.2.3:8080", "192.168.1.1:80", "172.20.0.1:80", "169.254.169.254:80",
		"100.64.0.1:80", "0.0.0.0:80", "[fe80::1%eth0]:80", "[fd00::1]:80", "[::ffff:127.0.0.1]:80", "[64:ff9b::a00:1]:80",
	} {
		if err := guarded.DialControl("tcp", address, nil); reasonOf(err) != ReasonAddress {
			t.Errorf("DialControl(%q) = %v, want an address_not_public refusal", address, err)
		}
	}
	for _, address := range []string{"8.8.8.8:443", "[2001:4860:4860::8888]:443", "93.184.216.34:80"} {
		if err := guarded.DialControl("tcp", address, nil); err != nil {
			t.Errorf("DialControl(%q) = %v, want it allowed", address, err)
		}
	}
	// What cannot be read as an address is refused: the check fails closed.
	for _, address := range []string{"", "no-port", "example.com:80", "[::1", "999.1.1.1:80"} {
		if err := guarded.DialControl("tcp", address, nil); reasonOf(err) != ReasonAddress {
			t.Errorf("DialControl(%q) = %v, want it refused", address, err)
		}
	}

	named := mustPolicy(t, Config{DenyPrivateNetworks: true, AllowedHosts: []string{"receiver.internal"}})
	for name, p := range map[string]*Policy{"not denied": mustPolicy(t, Config{}), "nil policy": nil, "zero policy": {}, "hosts are named": named} {
		for _, address := range []string{"127.0.0.1:80", "10.0.0.1:80", "[::1]:80", "garbage"} {
			if err := p.DialControl("tcp", address, nil); err != nil {
				t.Errorf("%s: DialControl(%q) = %v, want no check", name, address, err)
			}
		}
	}
}

// TestRefusalNamesTheRuleNotTheSecret: the text of a refusal carries the
// scheme, host or address it is about and the setting that refused it, and
// nothing of the path, the query or the credentials of the URL.
func TestRefusalNamesTheRuleNotTheSecret(t *testing.T) {
	t.Parallel()
	const secret = "s3cr3t-token"
	tests := []struct {
		cfg     Config
		raw     string
		want    Reason
		mention string
	}{
		{Config{DenyPrivateNetworks: true}, "http://user:" + secret + "@10.0.0.5/" + secret + "?key=" + secret, ReasonAddress, "webhooks.denyPrivateNetworks"},
		{Config{AllowedHosts: []string{"a.example"}}, "https://b.example/" + secret + "?key=" + secret, ReasonHost, "webhooks.allowedHosts"},
		{Config{AllowedSchemes: []string{"https"}}, "http://a.example/" + secret, ReasonScheme, "webhooks.allowedSchemes"},
		{Config{}, "ftp://a.example/" + secret, ReasonURL, "http(s)"},
	}
	for _, tt := range tests {
		err := mustPolicy(t, tt.cfg).Check(tt.raw)
		if reasonOf(err) != tt.want {
			t.Fatalf("Check(%q) = %v, want %s", tt.raw, err, tt.want)
		}
		if text := err.Error(); strings.Contains(text, secret) || !strings.Contains(text, tt.mention) || !strings.HasPrefix(text, "destination not allowed: ") {
			t.Errorf("refusal text %q: want it to mention %q and nothing of the URL's path, query or credentials", text, tt.mention)
		}
	}
}

func TestIsDeniedSeesThroughWrapping(t *testing.T) {
	t.Parallel()
	denied := mustPolicy(t, Config{DenyPrivateNetworks: true}).Check("http://127.0.0.1/")
	if !IsDenied(denied) {
		t.Fatalf("a refusal is not recognized: %v", denied)
	}
	wrapped := &url.Error{Op: "Post", URL: "http://127.0.0.1/", Err: fmt.Errorf("dial: %w", denied)}
	if !IsDenied(wrapped) {
		t.Error("a wrapped refusal is not recognized")
	}
	if IsDenied(nil) || IsDenied(errors.New("connection refused")) {
		t.Error("something else is taken for a refusal")
	}
}
