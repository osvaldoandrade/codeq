package webhookpolicy

import (
	"net"
	"net/http"
	"time"
)

// HTTPClient returns the client the server makes its callbacks with. Every
// request it sends, a redirect included, passes CheckURL first, and every
// connection it opens passes DialControl, so a destination is held to the
// policy when the call is made, whenever and however it was registered.
//
// The connection check sees the address the server connects to. Behind an
// HTTP proxy from the environment that address is the proxy, so the proxy
// has to hold the destination rules, and a proxy on a private address is
// refused while private networks are denied.
func (p *Policy) HTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   p.DialControl,
	}
	// The settings of http.DefaultTransport with the checked dialer, and with
	// more idle connections to one host: a busy receiver would get a new
	// connection for almost every callback otherwise.
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{Timeout: timeout, Transport: &checkedTransport{policy: p, next: transport}}
}

// checkedTransport applies the URL rules of the policy to every request
// before it reaches the transport that connects.
type checkedTransport struct {
	policy *Policy
	next   http.RoundTripper
}

// RoundTrip refuses a request whose URL the policy does not allow. Like
// every RoundTripper it closes the request body when it does not send it.
func (t *checkedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.policy.CheckURL(req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.next.RoundTrip(req)
}
