//go:build browser

// Package browser drives a headless Chrome from a test, over the pipe of the
// DevTools protocol. It has the few commands that the tests of the web console
// need, so the module does not depend on a library for all of the protocol.
package browser

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// programs are the browsers Start looks for, in this order, behind the one that
// CODEQ_BROWSER names.
var programs = []string{
	"google-chrome",
	"google-chrome-stable",
	"chromium",
	"chromium-browser",
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
}

// patience is how long the browser may take for one command. It is long because
// a shared machine can be busy with other things.
const patience = time.Minute

var errClosed = errors.New("the browser has closed its pipe")

// Browser is a running browser with a profile of its own.
type Browser struct {
	process  *exec.Cmd
	commands *os.File

	mu sync.Mutex
	// waiting has the channel of every command without an answer yet.
	waiting map[int64]chan message
	// pages has the pages by the session under which the browser reports on
	// them.
	pages  map[string]*Page
	last   int64
	closed bool
}

// message is a command, the answer to one, or an event. An answer has the ID of
// its command, and an event has none.
type message struct {
	ID      int64           `json:"id,omitempty"`
	Session string          `json:"sessionId,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Start starts a browser and closes it when the test ends. A test that needs a
// browser fails where there is none: skipped, it would look like a success.
func Start(tb testing.TB) *Browser {
	tb.Helper()
	profile, err := os.MkdirTemp("", "codeq-browser-")
	if err != nil {
		tb.Fatal(err)
	}
	// The browser reads commands from file descriptor 3 and writes to 4.
	commandsIn, commands, err := os.Pipe()
	if err != nil {
		tb.Fatal(err)
	}
	answers, answersIn, err := os.Pipe()
	if err != nil {
		tb.Fatal(err)
	}
	process := exec.Command(find(tb), //nolint:noctx // Close ends it, after the browser has written what it has to.
		"--headless=new", "--remote-debugging-pipe", "--user-data-dir="+profile,
		"--no-first-run", "--no-default-browser-check", "--disable-extensions", "--disable-sync",
		"--disable-background-networking", "--disable-component-update", "--disable-domain-reliability",
		"--hide-scrollbars", "--force-color-profile=srgb", "about:blank")
	process.ExtraFiles = []*os.File{commandsIn, answersIn}
	if err := process.Start(); err != nil {
		tb.Fatalf("start the browser: %v", err)
	}
	_, _ = commandsIn.Close(), answersIn.Close()
	b := &Browser{process: process, commands: commands, waiting: map[int64]chan message{}, pages: map[string]*Page{}}
	go b.read(answers)
	tb.Cleanup(func() {
		b.close(tb)
		// The last processes of the browser may still write to the profile.
		wait.Until(tb, wait.DefaultTimeout, "the profile of the browser to be removed", func() bool { return os.RemoveAll(profile) == nil })
	})
	return b
}

func find(tb testing.TB) string {
	tb.Helper()
	for _, program := range append([]string{os.Getenv("CODEQ_BROWSER")}, programs...) {
		if path, err := exec.LookPath(program); err == nil {
			return path
		}
	}
	tb.Fatalf("no browser: install Chrome or Chromium, or name one in CODEQ_BROWSER")
	return ""
}

func (b *Browser) close(tb testing.TB) {
	tb.Helper()
	_ = b.send("", "Browser.close", nil, nil)
	_ = b.commands.Close()
	ended := make(chan struct{})
	go func() {
		_ = b.process.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(wait.DefaultTimeout):
		_ = b.process.Process.Kill()
		<-ended
	}
}

// read hands out what the browser writes, until it closes the pipe.
func (b *Browser) read(answers *os.File) {
	defer func() { _ = answers.Close() }()
	in := bufio.NewReader(answers)
	for {
		raw, err := in.ReadBytes(0)
		if err != nil {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.closed = true
			for _, answer := range b.waiting {
				close(answer)
			}
			return
		}
		var m message
		if json.Unmarshal(raw[:len(raw)-1], &m) != nil {
			continue
		}
		b.mu.Lock()
		answer, page := b.waiting[m.ID], b.pages[m.Session]
		delete(b.waiting, m.ID)
		b.mu.Unlock()
		switch {
		case answer != nil:
			answer <- m
		case page != nil:
			page.hear(m)
		}
	}
}

// send runs one command and puts its answer into result.
func (b *Browser) send(session, method string, params, result any) error {
	answer := make(chan message, 1)
	encoded, err := json.Marshal(params)
	if err != nil {
		return err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errClosed
	}
	b.last++
	command := message{ID: b.last, Session: session, Method: method, Params: encoded}
	b.waiting[command.ID] = answer
	raw, err := json.Marshal(command)
	if err == nil {
		_, err = b.commands.Write(append(raw, 0))
	}
	b.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case m, open := <-answer:
		switch {
		case !open:
			return errClosed
		case m.Error != nil:
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		case result == nil:
			return nil
		}
		return json.Unmarshal(m.Result, result)
	case <-time.After(patience):
		return fmt.Errorf("%s: no answer from the browser in %s", method, patience)
	}
}
