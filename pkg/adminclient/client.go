// Package adminclient administers a codeQ server over its HTTP API: topics and their
// subscriptions, schedules, queues, dead letters, callbacks, the audit trail and the
// members of a cluster.
//
//	client, err := adminclient.New(adminclient.Config{
//		HTTPBaseURL: "https://codeq.example.com",
//		Token:       token,
//	})
//	if err != nil {
//		return err
//	}
//	defer client.Close()
//	stats, err := client.QueueStats(ctx, "send-email")
//
// The token is one that the server accepts from producers. docs/security/scopes.md of
// the server names the scope that each call needs.
//
// # Errors and outages
//
// An error of the server has its code, which errors.Is compares with the errors of
// pkg/domain:
//
//	if errors.Is(err, domain.ErrTopicInUse) { ... }
//
// errors.As finds the *domain.Error itself. Its RequestID is where to look in the log of
// the server and in the audit trail.
//
// A call tries the addresses in HTTPBaseURL, and returns an error when none of them
// answers. While the servers answer that no node leads, or that they cannot check the
// token, it waits for that to end, until its context does. So give it a deadline.
//
// When nobody knows whether a request was applied, because the connection broke for
// example, the client sends it again unless that can do something twice. So it does not
// repeat RunSchedule, PurgeQueue, RequeueDeadLetters, CleanupTasks, and
// TransferLeadership without a name. A call that has not found out what became of its
// request returns an error that matches domain.ErrOutcomeUnknown.
//
// Every node of a cluster answers a question from its own copy of the data. That can be
// a moment behind a change that another node has made.
//
// A server that is newer than this package can answer with a value that is not in the
// comment of a field, such as another Callback.Type. Such a value is no error.
//
// # Lists
//
// A list that has pages comes in two forms. ListTasks returns one page, and its
// NextCursor asks for the next one. Tasks walks over all pages:
//
//	for task, err := range client.Tasks(ctx, "send-email", adminclient.TaskQuery{State: domain.QueueStateDLQ}) {
//		if err != nil {
//			return err
//		}
//		fmt.Println(task.ID, task.Error)
//	}
//
// The loop gets an error once, as its last step. Limit is the size of a page in both
// forms, and 0 means the default of the server.
package adminclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// Config says where the server is and who the administrator is. HTTPBaseURL is
// required, and Token or TokenSource. New refuses a setting that would have no
// effect.
type Config struct {
	// HTTPBaseURL is the URL of the HTTP API, such as https://codeq.example.com.
	// Several nodes are separated by commas, and the client goes on to the next one
	// when a node does not answer.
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

	// TLS says whom to trust when that are not the CAs of the system. It needs an
	// https URL. RootCAs names the CA of the server, and Certificates has the
	// client's own certificate for a server that asks for one.
	TLS *tls.Config

	// Insecure says that an http URL is meant: the token travels readable for
	// everybody on the way. Without it New logs a warning for such a URL.
	Insecure bool

	// HTTPTransport carries the requests. Clients with the same one share its
	// connections. It brings its own TLS settings. Close does not close it.
	HTTPTransport http.RoundTripper

	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// Client administers a server. Its methods can be called from many goroutines at the
// same time. Make one with New, and end it with Close.
type Client struct {
	remote *remote.Remote
	life   *remote.Life
	api    *remote.HTTP
}

// New checks the settings and returns a client. It does not connect: the first call
// does.
func New(cfg Config) (*Client, error) {
	if len(remote.SplitAddresses(cfg.HTTPBaseURL)) == 0 {
		return nil, named(&remote.AddressError{Reason: noAddress})
	}
	server, err := remote.Settings{
		HTTPBaseURL: cfg.HTTPBaseURL, Token: cfg.Token, TokenSource: cfg.TokenSource,
		TLS: cfg.TLS, Insecure: cfg.Insecure, HTTPTransport: cfg.HTTPTransport, Logger: cfg.Logger,
	}.Remote()
	if err != nil {
		return nil, named(err)
	}
	return &Client{remote: server, life: remote.NewLife(), api: server.HTTP(nil)}, nil
}

// named returns err with the name of this package before it, as every method does.
func named(err error) error {
	var wrong *remote.AddressError
	if errors.As(err, &wrong) {
		err = &AddressError{Reason: wrong.Reason, err: err}
	}
	return fmt.Errorf("adminclient: %w", err)
}

// AddressError says that HTTPBaseURL is wrong: it is missing or no base URL, something else
// than codeQ answers there, or it has several addresses and ForceRemoveMember needs that of
// one node.
type AddressError struct {
	// Reason says what is wrong and does not name the field, for a program whose users
	// know the address by the name of a flag, for example.
	Reason string

	// err is the whole error: New finds what is wrong with the other fields too.
	err error
}

// noAddress is the Reason when there is no HTTPBaseURL.
const noAddress = "it is required"

func (e *AddressError) Error() string { return e.err.Error() }

// Unwrap returns what else the error says.
func (e *AddressError) Unwrap() error { return e.err }

// Close ends the calls that still run, with an error, and closes the connections.
// Calling it again does nothing.
func (c *Client) Close() error {
	c.life.End()
	c.remote.Close()
	return nil
}
