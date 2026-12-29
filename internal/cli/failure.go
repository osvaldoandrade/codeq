package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// failure is an error as the user reads it: what happened, and in a line of its own what
// to do about it.
type failure struct {
	text, advice string
	err          error
}

func (f *failure) Error() string {
	if f.advice == "" {
		return f.text
	}
	return f.text + "\n" + f.advice
}

func (f *failure) Unwrap() error { return f.err }

// advise adds what to do about it to an error.
func advise(err error, format string, args ...any) error {
	return &failure{text: err.Error(), advice: fmt.Sprintf(format, args...), err: err}
}

// explain returns the error of a client as the user reads it. It has what the server
// says, with its code, the status and the name of the request in the log of the server.
// Every other error stays as it is.
func (c *conn) explain(err error) error {
	c.settled()
	text, ofClient := withoutPackage(err)
	if !ofClient {
		return err
	}
	last := c.wire.last
	if errors.Is(err, errNobody) && last.broken != nil {
		text = last.node + ": " + last.broken.Error()
	}
	if unknown := domain.ErrOutcomeUnknown; errors.Is(err, unknown) && !strings.Contains(text, unknown.Code+": ") && !c.wire.shutOut() {
		text = unknown.Code + ": " + text
	}
	return &failure{text: printable(text) + last.reference(err, text), advice: c.advice(err), err: err}
}

// about explains the error of one step of a command. what is the step, and state says how
// far the command has come.
func (c *conn) about(what fmt.Stringer, err error, state string) error {
	f := &failure{text: err.Error(), err: err}
	_ = errors.As(c.explain(err), &f)
	text := f.text
	if what != nil {
		text = what.String() + ": " + text
	}
	return &failure{text: text, advice: strings.TrimSpace(state + " " + f.advice), err: err}
}

// withoutPackage returns the text of an error of a client without the name of its
// package, and with the name that a setting has here.
func withoutPackage(err error) (text string, ofClient bool) {
	if err == nil {
		return "", false
	}
	for _, name := range []string{"adminclient: ", "producerclient: ", "workerclient: "} {
		if text, ofClient = strings.CutPrefix(err.Error(), name); ofClient {
			break
		}
	}
	return strings.ReplaceAll(text, "HTTPBaseURL", "--base-url"), ofClient
}

// reference returns where to look for a refusal err: the status, if e is what it came with,
// and the request in the log of the server. It leaves out what the text has.
func (e *exchange) reference(err error, text string) string {
	var parts []string
	if e.refused() && !strings.Contains(text, strconv.Itoa(e.status)) {
		parts = append(parts, "HTTP "+strconv.Itoa(e.status))
	}
	if refusal, ok := errors.AsType[*domain.Error](err); ok && !strings.Contains(text, refusal.RequestID) {
		parts = append(parts, "request "+printable(refusal.RequestID))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// advice returns what to do about an error of a client, as far as there is something.
func (c *conn) advice(err error) string {
	switch {
	case c.wire.shutOut():
		return "The server has refused the connection. If it asks for a certificate, name yours with --client-cert and --client-key."
	case c.persistent && errors.Is(err, context.DeadlineExceeded):
		return "Run the command again: the cluster goes on from where it is."
	case errors.Is(err, domain.ErrOutcomeUnknown):
		return "Nobody knows whether the server has done it. " + firstNonEmpty(c.doubt, "Run the command again: twice does no harm.")
	case errors.Is(err, domain.ErrUnauthorized), errors.Is(err, domain.ErrForbidden):
		return c.anotherToken(errors.Is(err, domain.ErrForbidden))
	case noSuchRoute(err):
		return "The server is older than this command. codeq version --server shows its release."
	}
	if split, ok := errors.AsType[*adminclient.LeadershipSplitError](err); ok {
		return "codeq cluster transfer " + shellQuote(split.Leaders[0].NodeID) + " makes one node lead them all."
	}
	if wait, passes := domain.RetryAfter(err); passes {
		return fmt.Sprintf("The server has not done it. The same command can succeed in %v.", wait)
	}
	return c.wire.last.advice(err)
}

// anotherToken says how to get a token that the server accepts. lacking says that the one
// that it has refused is a good one, and only lacks a scope.
func (c *conn) anotherToken(lacking bool) string {
	setting, whoami := "--producer-token or CODEQ_PRODUCER_TOKEN", "codeq auth whoami"
	if c.asWorker {
		setting, whoami = "--worker-token or CODEQ_WORKER_TOKEN", "codeq auth whoami --worker"
	}
	switch {
	case lacking:
		return "Ask whoever issues the token for the scope. " + whoami + " shows what the token has."
	case c.token == defaultProducer:
		return "No token is set. Run codeq auth login, or name a token with " + setting + "."
	default:
		return "Run codeq auth login for a new token, or name another one with " + setting + "."
	}
}

// noSuchRoute reports whether err is the answer to a request that the server does not
// know. It has the code of something that does not exist, and no other than its text
// tells the two apart.
func noSuchRoute(err error) bool {
	return errors.Is(err, domain.ErrNotFound) && strings.Contains(err.Error(), "no such route")
}

// advice returns what to do about an exchange that has ended with err, when it is not the
// server that has refused the request.
func (e *exchange) advice(err error) string {
	var untrusted *tls.CertificateVerificationError
	switch {
	case e == nil:
		return ""
	case errors.As(err, &untrusted):
		return "If the server has a CA of its own, name that with --ca-cert or CODEQ_CA_CERT."
	case e.moved != "":
		return "Set --base-url or CODEQ_BASE_URL to " + printable(e.moved) + "."
	case e.broken != nil:
		return "Is --base-url or CODEQ_BASE_URL the address of a server that runs?"
	case errors.Is(err, context.DeadlineExceeded):
		return "Run the command again when the server is well."
	default:
		return ""
	}
}
