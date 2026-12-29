package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/briandowns/spinner"
	"github.com/spf13/cobra"

	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

const (
	// answerIn is how long a command waits for an answer. While no node leads the cluster
	// it asks again until then.
	answerIn = 30 * time.Second
	// bulkIn is the same for a request about many tasks or queues, on which the server
	// works for up to 45 seconds.
	bulkIn = 90 * time.Second
	// lag is longer than a node of a healthy cluster is behind the leader, which tells it of
	// a change after 50 to 100 ms.
	lag = 250 * time.Millisecond
)

var errNoToken = errors.New("token is required (run `codeq auth login` or set token)")

// conn is the connection of a command to the server. It makes one call at a time.
type conn struct {
	*app
	cmd            *cobra.Command
	stdout, stderr io.Writer
	format         format
	token          string
	wire           *wire
	api            *adminclient.Client

	// doubt says how to find out whether the server has done what the command asked for.
	// It is for a change whose answer got lost.
	doubt string
	// doing returns what somebody at a terminal sees while the command waits.
	doing func() string
	// persistent says that the command goes on although nobody answers for a while.
	persistent bool
	// finish ends what belongs to the call that is under way.
	finish func()
	turn   *spinner.Spinner
	said   string
}

// online returns the function of a command that talks to the server.
func (a *app) online(run func(c *conn, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		c, err := a.connect(cmd)
		if err != nil {
			return err
		}
		defer c.close()
		return c.explain(run(c, args))
	}
}

// connect returns the connection of cmd. It sends nothing.
func (a *app) connect(cmd *cobra.Command) (*conn, error) {
	token := producerAuthToken(a.producerToken, a.workerToken)
	if a.asWorker {
		token = producerAuthToken(a.workerToken, a.producerToken)
	}
	if token == "" {
		return nil, errNoToken
	}
	transport, err := a.transport()
	if err != nil {
		return nil, err
	}
	c := &conn{
		app: a, cmd: cmd, stdout: cmd.OutOrStdout(), stderr: cmd.ErrOrStderr(),
		format: formatOf(cmd), token: token, doing: func() string { return "Waiting for the server" },
	}
	c.wire = &wire{
		next: transport,
		// The first address gets a second try, because its server can be about to start.
		patience: len(strings.Split(a.baseURL, ",")) + 1,
		repeated: func(refusal *exchange) { c.waiting(refusal.refusal()) },
	}
	c.api, err = adminclient.New(adminclient.Config{HTTPBaseURL: a.baseURL, Token: token, HTTPTransport: c.wire, Logger: silent()})
	return c, c.explain(err)
}

// transport returns what the requests to the server go through.
func (a *app) transport() (http.RoundTripper, error) {
	transport, err := a.open(&a.tls)
	if err != nil || !a.role {
		return transport, err
	}
	return asAdmin{transport}, nil
}

// producer returns the client for what a producer does. It sends its requests like that of
// c, and has nothing to be closed.
func (c *conn) producer() (*producerclient.Client, error) {
	return producerclient.New(producerclient.Config{HTTPBaseURL: c.baseURL, Token: c.token, HTTPTransport: c.wire, Logger: silent()})
}

// silent returns the log of a client that has nothing to say which its errors do not.
func silent() *slog.Logger { return slog.New(slog.DiscardHandler) }

func (c *conn) close() {
	c.settled()
	_ = c.api.Close()
}

// overdue is why a call has ended that took too long. missed is what it did not do in time.
type overdue struct {
	missed string
	limit  time.Duration
}

func (e *overdue) Error() string { return fmt.Sprintf("not %s within %v", e.missed, e.limit) }

// Is lets the error match both ends of a context, because it is the reason of either.
func (e *overdue) Is(target error) bool {
	return target == context.DeadlineExceeded || target == context.Canceled
}

// errNobody is why a call has ended that found no server.
var errNobody = errors.New("no server answers")

// within returns the context of the next call. It ends after limit, and when nobody
// answers.
func (c *conn) within(limit time.Duration) context.Context {
	return c.next(context.WithTimeoutCause(c.cmd.Context(), limit, &overdue{"finished", limit}))
}

// next begins a call. It returns the context of that, which ends with parent and when nobody
// answers. end is called once the call has returned.
func (c *conn) next(parent context.Context, end func()) context.Context {
	c.settled()
	ctx, giveUp := context.WithCancelCause(parent)
	c.wire.begin(func() {
		if !c.persistent {
			giveUp(errNobody)
		}
	})
	c.show()
	c.finish = func() {
		giveUp(nil)
		end()
		c.hide()
	}
	return ctx
}

// settled notes that the call has returned. Whatever the command prints comes after it.
func (c *conn) settled() {
	if c.finish != nil {
		c.finish()
		c.finish = nil
	}
}

// catchUp waits until every node has what was changed right before the command, as the one
// before it in a script has done. The API has no read that goes to the leader, so a command
// begins with this when it changes something according to what it reads.
func (c *conn) catchUp() {
	c.settled()
	time.Sleep(lag)
}

// answer returns the last answer of the server, byte for byte.
func (c *conn) answer() []byte { return c.wire.last.body.Bytes() }

// show tells somebody at a terminal that the command waits for the server.
func (c *conn) show() {
	if c.stderr != io.Writer(os.Stderr) {
		return
	}
	doing := c.doing
	c.turn = spinner.New(spinner.CharSets[14], 120*time.Millisecond, spinner.WithWriterFile(os.Stderr))
	c.turn.PreUpdate = func(turn *spinner.Spinner) { turn.Suffix = " " + doing() }
	c.turn.Start() // it shows nothing where there is no terminal
}

func (c *conn) hide() {
	if c.turn != nil {
		c.turn.Stop()
		c.turn = nil
	}
}

// waiting says what a command waits for, once for every reason.
func (c *conn) waiting(reason string) {
	if reason == c.said {
		return
	}
	c.said = reason
	c.hide()
	_, _ = fmt.Fprintln(c.stderr, "waiting:", printable(reason))
	c.show()
}
