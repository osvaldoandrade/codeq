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
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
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
	if code := domain.ErrOutcomeUnknown.Code + ": "; c.unknown(err) && !strings.Contains(text, code) {
		text = code + text
	}
	return &failure{text: last.located(err, printable(text)), advice: c.advice(err), err: err}
}

// unknown reports whether nobody knows if the server has done what it was asked for. Of a
// message that not all subscriptions have the server says so.
func (c *conn) unknown(err error) bool {
	return errors.Is(err, domain.ErrOutcomeUnknown) && !errors.Is(err, domain.ErrPublishIncomplete) && !c.wire.shutOut()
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
// package, and with the name that the address of the server has here.
func withoutPackage(err error) (text string, ofClient bool) {
	if err == nil {
		return "", false
	}
	if reason, wrong := wrongAddress(err); wrong {
		return "--base-url: " + reason, true
	}
	for _, name := range []string{"adminclient: ", "producerclient: ", "workerclient: "} {
		if text, ofClient = strings.CutPrefix(err.Error(), name); ofClient {
			break
		}
	}
	return text, ofClient
}

// wrongAddress returns what is wrong with the address of the server, if a client says that.
func wrongAddress(err error) (reason string, wrong bool) {
	if e, ok := errors.AsType[*adminclient.AddressError](err); ok {
		return e.Reason, true
	}
	if e, ok := errors.AsType[*producerclient.AddressError](err); ok {
		return e.Reason, true
	}
	if e, ok := errors.AsType[*workerclient.AddressError](err); ok {
		return e.Reason, true
	}
	return "", false
}

// located returns the text of err with where to look for a refusal: the status, if e is what
// it came with, and the name of the request in the log of the server.
func (e *exchange) located(err error, text string) string {
	var parts []string
	if e.refused() && !strings.Contains(text, strconv.Itoa(e.status)) {
		parts = append(parts, "HTTP "+strconv.Itoa(e.status))
	}
	if refusal, ok := errors.AsType[*domain.Error](err); ok && refusal.RequestID != "" {
		request := "request " + printable(refusal.RequestID)
		text = strings.Replace(text, " ("+request+")", "", 1) // the clients put it there for one code
		parts = append(parts, request)
	}
	if len(parts) == 0 {
		return text
	}
	return text + " (" + strings.Join(parts, ", ") + ")"
}

// advice returns what to do about an error of a client, as far as there is something.
func (c *conn) advice(err error) string {
	switch {
	case c.wire.shutOut():
		return "The server has refused the connection. If it asks for a certificate, name yours with --client-cert and --client-key."
	case c.persistent && errors.Is(err, context.DeadlineExceeded):
		return "Run the command again: the cluster goes on from where it is."
	case c.unknown(err):
		return "Nobody knows whether the server has done it. " + firstNonEmpty(c.doubt, "Run the command again: twice does no harm.")
	case errors.Is(err, domain.ErrPublishIncomplete):
		return c.doubt
	case errors.Is(err, domain.ErrUnauthorized), errors.Is(err, domain.ErrForbidden):
		return c.anotherToken(errors.Is(err, domain.ErrForbidden))
	case noSuchRoute(err):
		return "The server is older than this command. codeq version --server shows its release."
	}
	if split, ok := errors.AsType[*adminclient.LeadershipSplitError](err); ok {
		return "codeq cluster transfer " + shellQuote(split.Leaders[0].NodeID) + " makes one node lead them all."
	}
	return firstNonEmpty(later(err), c.wire.last.advice(err))
}

// later says when to try again after a refusal that passes by itself, and nothing for
// another error.
func later(err error) string {
	wait, passes := domain.RetryAfter(err)
	switch {
	case !passes:
		return ""
	case errors.Is(err, context.DeadlineExceeded): // the command has tried again itself
		return "The server has not done it. Run the command again when it is well."
	default:
		return fmt.Sprintf("The server has not done it. The same command can succeed in %v.", wait)
	}
}

// anotherToken says how to get a token that the server accepts. lacking says that the one
// that it has refused is a good one, which only lacks something, such as a scope.
func (c *conn) anotherToken(lacking bool) string {
	setting, whoami := "--producer-token or CODEQ_PRODUCER_TOKEN", "codeq auth whoami"
	if c.asWorker {
		setting, whoami = "--worker-token or CODEQ_WORKER_TOKEN", "codeq auth whoami --worker"
	}
	switch {
	case lacking:
		return "Ask whoever issues the token for one that allows this. " + whoami + " shows what the token has."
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
	case !e.refused(): // it was no JSON
		return "Is --base-url or CODEQ_BASE_URL the address of codeQ?"
	default:
		return ""
	}
}
