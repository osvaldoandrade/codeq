// Package producerclient creates tasks on a codeQ server, publishes messages to its topics
// and reads what became of the tasks.
//
//	client, err := producerclient.New(producerclient.Config{
//		HTTPBaseURL: "https://codeq.example.com",
//		Token:       token,
//	})
//	if err != nil {
//		return err
//	}
//	defer client.Close()
//	id, err := client.Produce(ctx, producerclient.CreateRequest{
//		Command: "send-email",
//		Payload: []byte(`{"to":"ada@example.com"}`),
//	})
//
// Produce creates one task for the workers of a command. Publish gives a message to the
// subscriptions of a topic, and each of them gets a task of its own.
//
// # Outages
//
// A call goes on trying until its context ends while the server does not answer, no
// node leads, or it is not known whether the request was applied. It sends a create or a
// message again under the same ID, so the server has each task once, however often it
// was sent. Give the context a deadline: it is what bounds a call. The error then
// matches the error of the context and says how the last try failed.
//
// A call returns at once when the server refuses the request. The error has the code
// of the server, which errors.Is compares with the errors of pkg/domain:
//
//	if errors.Is(err, domain.ErrQueueFull) { ... }
//
// domain.RetryAfter says whether the same request may succeed later, and when.
package producerclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// Config says where the server is and who the producer is. Addr or HTTPBaseURL is
// required, and Token or TokenSource. New refuses a setting that would have no
// effect.
type Config struct {
	// Addr is the producer stream of the server (producerStreamAddr), as
	// host:port. Creates, messages and cancels go over it when it is set, which costs
	// the server less than a request for each.
	//
	// The nodes of a cluster are separated by commas. The client uses one
	// connection. It begins with any of the nodes, goes on to the next one when a
	// node does not answer, and to the leader when a node names it.
	//
	// A node takes from its streams the tasks for the shards that it leads, and one
	// node normally leads all of them. Where the leaders are spread over the nodes,
	// leave Addr empty: over HTTPBaseURL each task gets to its leader.
	Addr string

	// HTTPBaseURL is the URL of the HTTP API, such as https://codeq.example.com.
	// Without Addr everything goes there. Get, Result and WaitResult need it in any
	// case, because a stream cannot read. Several nodes are separated by commas, and
	// the client goes on to the next one when a node does not answer.
	HTTPBaseURL string

	// Token goes with every request. Set either Token or TokenSource.
	Token string

	// TokenSource returns the token, for tokens that end. The client asks for one
	// before its first request, keeps it, and asks again when the server has
	// refused it. refused is that token then, and empty the first time. A source
	// that keeps its tokens must not return this one again.
	//
	// The call that needed the token returns the error of a source that has none,
	// at once: only the source knows whether waiting helps, and it can wait itself,
	// until ctx ends. The client never calls TokenSource twice at the same time.
	TokenSource func(ctx context.Context, refused string) (token string, err error)

	// TLS encrypts the connections. An empty &tls.Config{} trusts the CAs of the
	// system, and so does an https URL without it. RootCAs names the CA of the
	// server, and Certificates has the client's own certificate for a server that
	// asks for one; GetClientCertificate can return one that is renewed while the
	// client runs. TLS wins over transport credentials in DialOptions.
	TLS *tls.Config

	// Insecure says that the connections are meant to be in plaintext, as they are
	// to a server on the same machine: the token and the payloads travel readable
	// for everybody on the way. Without it New logs a warning about a connection in
	// plaintext. It excludes TLS and an https URL.
	Insecure bool

	// DialOptions are passed on to grpc.NewClient. They need Addr. When neither TLS
	// nor Insecure is set, they have to bring the transport credentials.
	DialOptions []grpc.DialOption

	// HTTPTransport carries the requests to HTTPBaseURL. Clients with the same one
	// share its connections, which helps a process with a client for each of many
	// tenants. It brings its own TLS settings. Close does not close it.
	HTTPTransport http.RoundTripper

	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// Client creates tasks and publishes messages. Its methods can be called from many
// goroutines at the same time. Make one with New, and end it with Close.
type Client struct {
	remote *remote.Remote
	life   *remote.Life
	// out is how creates, messages and cancels reach the server.
	out transport
	// api is the HTTP API, and nil without HTTPBaseURL.
	api      *remote.HTTP
	sessions sessions
}

// transport is how creates, messages and cancels reach the server.
type transport interface {
	// nodes returns the addresses.
	nodes() *remote.Addresses
	// create sends the creates once, and notes in each one what the server has answered.
	// It returns an error when there is no answer, or one that is for all of them.
	create(ctx context.Context, creates []*create) error
	// closes reports whether create returns by itself when the client is closed, with a
	// context that goes on.
	closes() bool
	// cancel sends the cancel of a task until it is answered.
	cancel(ctx context.Context, taskID, reason string) (domain.TaskStatus, error)
	// publish sends a message until it is answered, and returns how many tasks it has
	// become.
	publish(ctx context.Context, m *PublishRequest) (tasks int, err error)
	// close ends the connections. No other method is called after it.
	close()
}

// New checks the settings and returns a client. It does not connect: the first call
// does.
func New(cfg Config) (*Client, error) {
	if len(remote.SplitAddresses(cfg.Addr)) == 0 && len(remote.SplitAddresses(cfg.HTTPBaseURL)) == 0 {
		return nil, errors.New("producerclient: Addr or HTTPBaseURL is required")
	}
	server, err := remote.Settings{
		Addr: cfg.Addr, HTTPBaseURL: cfg.HTTPBaseURL, Token: cfg.Token, TokenSource: cfg.TokenSource,
		TLS: cfg.TLS, Insecure: cfg.Insecure, DialOptions: cfg.DialOptions, HTTPTransport: cfg.HTTPTransport, Logger: cfg.Logger,
	}.Remote()
	if err != nil {
		return nil, named(err)
	}
	c := &Client{remote: server, life: remote.NewLife()}
	if server.URLs != nil {
		c.api = server.HTTP(nil)
		c.out = &overHTTP{api: c.api}
	}
	if server.Streams != nil {
		c.out = newOverStream(c.life.Context(), server, openStream)
	}
	return c, nil
}

// named returns err with the name of this package before it, as every method does.
func named(err error) error {
	var wrong *remote.AddressError
	if errors.As(err, &wrong) {
		err = &AddressError{Field: wrong.Field, Reason: wrong.Reason, err: err}
	}
	return fmt.Errorf("producerclient: %w", err)
}

// AddressError says that an address in the Config is wrong: it is none, or something else
// than codeQ answers there.
type AddressError struct {
	// Field is the field of Config that has the address, Addr or HTTPBaseURL.
	Field string
	// Reason says what is wrong and does not name the field, for a program whose users
	// know the address by the name of a flag, for example.
	Reason string

	// err is the whole error: New finds what is wrong with the other fields too.
	err error
}

func (e *AddressError) Error() string { return e.err.Error() }

// Unwrap returns what else the error says.
func (e *AddressError) Unwrap() error { return e.err }

// Close ends the calls that still wait, with an error, and closes the connections.
// A create or a message whose call ends this way may have been applied. Calling Close
// again does nothing.
func (c *Client) Close() error {
	c.life.End()
	c.out.close()
	c.sessions.close()
	c.remote.Close()
	return nil
}
