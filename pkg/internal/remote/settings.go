package remote

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

// Settings are the settings that the clients have in common. They have the names of
// the fields of their Configs, which the errors use too.
type Settings struct {
	Addr        string
	HTTPBaseURL string

	Token       string
	TokenSource TokenSource

	TLS           *tls.Config
	Insecure      bool
	DialOptions   []grpc.DialOption
	HTTPTransport http.RoundTripper
	Logger        *slog.Logger
}

// Remote is how a client reaches the server.
type Remote struct {
	Tokens *Tokens
	Logger *slog.Logger
	// Streams are the addresses of a gRPC listener, and nil without Settings.Addr.
	// Dial returns the options to dial them with.
	Streams *Addresses
	Dial    []grpc.DialOption
	// URLs are the base URLs of the HTTP API, and nil without Settings.HTTPBaseURL.
	URLs *Addresses

	transport http.RoundTripper
	// own is the transport that the client has made for itself.
	own *http.Transport
}

// Remote checks the settings. It refuses one that would have no effect, and warns
// about a connection that is not encrypted by mistake.
func (s Settings) Remote() (*Remote, error) {
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	r := &Remote{Tokens: NewTokens(s.Token, s.TokenSource), Logger: s.Logger, transport: s.HTTPTransport}
	streams := SplitAddresses(s.Addr)
	urls, err := baseURLs(s.HTTPBaseURL)
	if err := errors.Join(noURLs(streams), err, s.contradictions(streams, urls)); err != nil {
		return nil, err
	}
	if len(streams) > 0 {
		r.Streams, r.Dial = NewAddresses(streams), s.dialOptions()
	}
	if len(urls) > 0 {
		r.URLs = NewAddresses(urls)
		if r.transport == nil {
			r.own = NewTransport()
			r.own.TLSClientConfig = s.TLS.Clone()
			r.transport = r.own
		}
	}
	for _, node := range s.plaintext(streams, urls) {
		if !s.Insecure {
			s.Logger.Warn("the connection to codeQ is not encrypted: set TLS or an https URL, or Insecure if that is meant", "addr", node)
		}
	}
	return r, nil
}

// contradictions refuses settings that exclude each other or have no effect.
func (s Settings) contradictions(streams, urls []string) error {
	return errors.Join(append(s.withoutEffect(streams, urls),
		refuse(strings.TrimSpace(s.Token) == "" && s.TokenSource == nil, "Token or TokenSource is required"),
		refuse(s.Token != "" && s.TokenSource != nil, "Token and TokenSource exclude each other"),
		refuse(s.TLS != nil && s.Insecure, "TLS and Insecure exclude each other"),
		refuse(s.TLS != nil && hasScheme(urls, "http"), "TLS does not encrypt the connection to an http URL: use https"),
	)...)
}

func (s Settings) withoutEffect(streams, urls []string) []error {
	onlyURLs := len(streams) == 0 && len(urls) > 0
	return []error{
		refuse(s.HTTPTransport != nil && s.TLS != nil && onlyURLs, "HTTPTransport brings its own TLS settings, so TLS has no effect"),
		refuse(s.Insecure && onlyURLs && !hasScheme(urls, "http"), "Insecure has no effect on an https URL"),
		refuse(s.HTTPTransport != nil && len(urls) == 0, "HTTPTransport needs HTTPBaseURL"),
		refuse(len(s.DialOptions) > 0 && len(streams) == 0, "DialOptions need Addr"),
	}
}

func refuse(wrong bool, why string) error {
	if wrong {
		return errors.New(why)
	}
	return nil
}

func hasScheme(urls []string, scheme string) bool {
	return slices.ContainsFunc(urls, func(u string) bool { return strings.HasPrefix(u, scheme+"://") })
}

// plaintext returns the addresses to which the connection is not encrypted. The
// options of a caller can encrypt a stream, and cannot be asked whether they do.
func (s Settings) plaintext(streams, urls []string) []string {
	var open []string
	if s.TLS == nil && len(s.DialOptions) == 0 {
		open = append(open, streams...)
	}
	for _, u := range urls {
		if hasScheme([]string{u}, "http") {
			open = append(open, u)
		}
	}
	return open
}

// dialOptions returns what secures the connection to a stream, what keeps it, and
// what the caller adds. A later option wins over an earlier one, and the order is
// such that credentials always win over plaintext.
func (s Settings) dialOptions() []grpc.DialOption {
	options := []grpc.DialOption{
		// A batch of tasks can be larger than the 4 MiB that gRPC takes unless it
		// is told otherwise. The limits of the server bound what comes.
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32)),
		// A worker waits for tasks and says nothing meanwhile. Without a ping it
		// would not notice that the network to its node is gone.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, Timeout: maxSilence}),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.DefaultConfig, MinConnectTimeout: dialer.Timeout}),
		// gRPC would ask the DNS for the settings of a service as well, and codeQ has none
		// there. A DNS server that does not answer that holds up every connection.
		grpc.WithDisableServiceConfig(),
	}
	if s.Insecure || s.TLS == nil && len(s.DialOptions) == 0 {
		options = append(options, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	options = append(options, s.DialOptions...)
	if s.TLS != nil {
		options = append(options, grpc.WithTransportCredentials(credentials.NewTLS(s.TLS)))
	}
	return options
}

// HTTP returns what sends the requests to the HTTP API. header goes with every one.
func (r *Remote) HTTP(header http.Header) *HTTP {
	return NewHTTP(r.transport, r.URLs, r.Tokens, header)
}

// Close closes the connections that the client has made for itself and does not use.
func (r *Remote) Close() {
	if r.own != nil {
		r.own.CloseIdleConnections()
	}
}

// AddressError says that an address in the Settings is wrong: it is none, or something else
// than codeQ is there.
type AddressError struct {
	// Field is Addr or HTTPBaseURL.
	Field string
	// Reason says why, and does not name the field.
	Reason string
}

func (e *AddressError) Error() string { return e.Field + ": " + e.Reason }

func wrongAddr(format string, args ...any) error {
	return &AddressError{Field: "Addr", Reason: fmt.Sprintf(format, args...)}
}

// WrongURL returns the error for a wrong HTTPBaseURL.
func WrongURL(format string, args ...any) error {
	return &AddressError{Field: "HTTPBaseURL", Reason: fmt.Sprintf(format, args...)}
}

// noURLs refuses a URL as the address of a stream. gRPC takes it for the name of a host, and
// the client would look for that host without end.
func noURLs(streams []string) error {
	if hasScheme(streams, "http") || hasScheme(streams, "https") {
		return wrongAddr("it is host:port, and not a URL")
	}
	return nil
}

// baseURLs returns the base URLs of a setting, without a slash at the end.
func baseURLs(setting string) ([]string, error) {
	urls := SplitAddresses(setting)
	for i, raw := range urls {
		urls[i] = strings.TrimRight(raw, "/")
		u, err := url.Parse(urls[i])
		switch {
		case err != nil: // its text has the URL, and that can have a password
			return nil, WrongURL("it is not a URL")
		case u.Scheme != "http" && u.Scheme != "https" || u.Host == "":
			return nil, WrongURL("it is not an http or https URL: %q", u.Redacted())
		case u.User != nil, u.RawQuery != "", u.Fragment != "":
			return nil, WrongURL("it can have a scheme, a host and a path, and nothing else: %q", u.Redacted())
		case strings.HasSuffix(u.Path, "/v1/codeq"):
			return nil, WrongURL("it is the part before /v1/codeq, which the client adds itself: %q", u.Redacted())
		}
	}
	return urls, nil
}
