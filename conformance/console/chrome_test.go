//go:build browser

package console

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// The tests of the web console drive a headless Chrome over the pipe of its
// DevTools protocol. This file and console_page_test.go have the few commands
// they need, so the module does not depend on a library for all of the protocol.

// chromes are the programs startChrome looks for, in this order, behind the one
// that CODEQ_BROWSER names.
var chromes = []string{
	"google-chrome",
	"google-chrome-stable",
	"chromium",
	"chromium-browser",
	"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
}

// chromePatience is how long the browser may take for one command, and a page to
// become what a test waits for. It is long because a shared machine can be busy
// with other things.
const chromePatience = time.Minute

var errChromeClosed = errors.New("the browser has closed its pipe")

// chrome is a running browser with a profile of its own.
type chrome struct {
	process  *exec.Cmd
	commands *os.File

	mu sync.Mutex
	// waiting has the channel of every command without an answer yet.
	waiting map[int64]chan chromeMessage
	// pages has the pages by the session under which the browser reports on
	// them.
	pages  map[string]*chromePage
	last   int64
	closed bool
}

// chromeMessage is a command, the answer to one, or an event. An answer has the ID
// of its command, and an event has none.
type chromeMessage struct {
	ID      int64           `json:"id,omitempty"`
	Session string          `json:"sessionId,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// withMouse gives the pages a mouse. A runner has none, so there the browser would tell them
// that nothing can hover, and the console would treat the pointer of a test as a finger.
const withMouse = "--blink-settings=primaryHoverType=2,availableHoverTypes=2,primaryPointerType=4,availablePointerTypes=4"

// startChrome starts a browser and closes it when the test ends. A test that needs
// a browser fails where there is none: skipped, it would look like a success.
func startChrome(t *testing.T) *chrome {
	t.Helper()
	profile := t.TempDir()
	// The browser reads commands from file descriptor 3 and writes to 4.
	commandsIn, commands, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	answers, answersIn, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// No context ends it: close asks it to end, and it writes what it has to.
	process := exec.CommandContext(context.Background(), findChrome(t),
		"--headless=new", "--remote-debugging-pipe", "--user-data-dir="+profile,
		"--no-first-run", "--no-default-browser-check", "--disable-extensions", "--disable-sync",
		"--disable-background-networking", "--disable-component-update", "--disable-domain-reliability",
		"--hide-scrollbars", "--force-color-profile=srgb", withMouse, "about:blank")
	process.ExtraFiles = []*os.File{commandsIn, answersIn}
	if err := process.Start(); err != nil {
		t.Fatalf("start the browser: %v", err)
	}
	_, _ = commandsIn.Close(), answersIn.Close()
	b := &chrome{process: process, commands: commands, waiting: map[int64]chan chromeMessage{}, pages: map[string]*chromePage{}}
	go b.read(answers)
	t.Cleanup(func() {
		b.close(t)
		// The last processes of the browser may still write to the profile, and
		// removing the directory of a test does not wait for them.
		wait.Until(t, suite.Patience, "the profile of the browser to be removed", func() bool { return os.RemoveAll(profile) == nil })
	})
	return b
}

func findChrome(t *testing.T) string {
	t.Helper()
	for _, program := range append([]string{os.Getenv("CODEQ_BROWSER")}, chromes...) {
		if path, err := exec.LookPath(program); err == nil {
			return path
		}
	}
	t.Fatal("no browser: install Chrome or Chromium, or name one in CODEQ_BROWSER")
	return ""
}

func (b *chrome) close(t *testing.T) {
	t.Helper()
	_ = b.send("", "Browser.close", nil, nil)
	_ = b.commands.Close()
	ended := make(chan struct{})
	go func() {
		_ = b.process.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(suite.Patience):
		_ = b.process.Process.Kill()
		<-ended
	}
}

// read hands out what the browser writes, until it closes the pipe.
func (b *chrome) read(answers *os.File) {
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
		var m chromeMessage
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
func (b *chrome) send(session, method string, params, result any) error {
	answer := make(chan chromeMessage, 1)
	encoded, err := json.Marshal(params)
	if err != nil {
		return err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errChromeClosed
	}
	b.last++
	command := chromeMessage{ID: b.last, Session: session, Method: method, Params: encoded}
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
			return errChromeClosed
		case m.Error != nil:
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		case result == nil:
			return nil
		}
		return json.Unmarshal(m.Result, result)
	case <-time.After(chromePatience):
		return fmt.Errorf("%s: no answer from the browser in %s", method, chromePatience)
	}
}
