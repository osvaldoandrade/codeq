//go:build browser

package console

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// chromePage is one tab. It has cookies and storage of its own, like the only
// window of a browser in private mode.
type chromePage struct {
	t       *testing.T
	browser *chrome
	session string

	mu      sync.Mutex
	sent    []string
	trouble []string
}

// page opens a tab.
func (b *chrome) page(t *testing.T) *chromePage {
	t.Helper()
	p := &chromePage{t: t, browser: b}
	var made struct {
		Context string `json:"browserContextId"`
		Target  string `json:"targetId"`
		Session string `json:"sessionId"`
	}
	for _, step := range []struct {
		method string
		params func() any
	}{
		{"Target.createBrowserContext", func() any { return nil }},
		{"Target.createTarget", func() any { return map[string]any{"url": "about:blank", "browserContextId": made.Context} }},
		{"Target.attachToTarget", func() any { return map[string]any{"targetId": made.Target, "flatten": true} }},
	} {
		if err := b.send("", step.method, step.params(), &made); err != nil {
			t.Fatal(err)
		}
	}
	p.session = made.Session
	b.mu.Lock()
	b.pages[p.session] = p
	b.mu.Unlock()
	for _, domain := range []string{"Page", "Runtime", "Log", "Network"} {
		p.send(domain+".enable", nil, nil)
	}
	// Without the focus of the window, :focus-visible matches nothing.
	p.send("Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}, nil)
	return p
}

func (p *chromePage) send(method string, params, result any) {
	p.t.Helper()
	if err := p.browser.send(p.session, method, params, result); err != nil {
		p.t.Fatal(err)
	}
}

// hear notes the requests of the page and everything that went wrong in it.
func (p *chromePage) hear(event chromeMessage) {
	var said struct {
		Request struct {
			Method string `json:"method"`
			URL    string `json:"url"`
		} `json:"request"`
		Details struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
		Entry struct {
			Source string `json:"source"`
			Level  string `json:"level"`
			Text   string `json:"text"`
			URL    string `json:"url"`
		} `json:"entry"`
	}
	if json.Unmarshal(event.Params, &said) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch event.Method {
	case "Network.requestWillBeSent":
		p.sent = append(p.sent, said.Request.Method+" "+said.Request.URL)
	case "Runtime.exceptionThrown":
		p.trouble = append(p.trouble, said.Details.Text+" "+said.Details.Exception.Description)
	case "Log.entryAdded":
		// An answer with an error status is an entry too, and not a defect of
		// the page.
		if said.Entry.Source != "network" {
			p.trouble = append(p.trouble, fmt.Sprintf("%s %s: %s %s", said.Entry.Source, said.Entry.Level, said.Entry.Text, said.Entry.URL))
		}
	}
}

// requests returns the method and the address of every request so far.
func (p *chromePage) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sent)
}

// complaints returns the exceptions of the scripts and what the browser refused
// to do, for example because of the content security policy.
func (p *chromePage) complaints() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.trouble)
}

// open goes to an address.
func (p *chromePage) open(address string) {
	p.t.Helper()
	var gone struct {
		Error string `json:"errorText"`
	}
	p.send("Page.navigate", map[string]any{"url": address}, &gone)
	if gone.Error != "" {
		p.t.Fatalf("open %s: %s", address, gone.Error)
	}
	p.until("the page to be loaded", `document.readyState === 'complete' && location.href !== 'about:blank'`)
}

// eval runs an expression in the page and puts its value into result.
func (p *chromePage) eval(expression string, result any) {
	p.t.Helper()
	if err := p.try(expression, result); err != nil {
		p.t.Fatalf("%s: %v", expression, err)
	}
}

func (p *chromePage) try(expression string, result any) error {
	var answer struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		Details *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	params := map[string]any{"expression": expression, "returnByValue": true, "awaitPromise": true}
	if err := p.browser.send(p.session, "Runtime.evaluate", params, &answer); err != nil {
		return err
	}
	if answer.Details != nil {
		return fmt.Errorf("%s %s", answer.Details.Text, answer.Details.Exception.Description)
	}
	if result == nil || len(answer.Result.Value) == 0 {
		return nil
	}
	return json.Unmarshal(answer.Result.Value, result)
}

// until waits until the condition, an expression, holds in the page. what names
// it in the failure, which also shows the text of the page.
func (p *chromePage) until(what, condition string) {
	p.t.Helper()
	var last error
	if wait.Poll(chromePatience, func() bool {
		var holds bool
		// The page may be on its way to another address.
		last = p.try("Boolean("+condition+")", &holds)
		return last == nil && holds
	}) {
		return
	}
	var text string
	_ = p.try(`location.href + '\n' + document.body.innerText`, &text)
	p.t.Fatalf("waited %s for %s (last error: %v). The page:\n%s\ncomplaints: %q", chromePatience, what, last, text, p.complaints())
}

// shows waits until the page shows the text.
func (p *chromePage) shows(text string) {
	p.t.Helper()
	p.until(fmt.Sprintf("the text %q", text), "document.body.innerText.includes("+jsString(text)+")")
}

// jsString writes a text as a literal of JavaScript.
func jsString(text string) string {
	encoded, _ := json.Marshal(text)
	return string(encoded)
}

// findTarget finds a visible element by a selector and its label or its text, and
// tells where to click it: a point where nothing else is above it.
const findTarget = `((selector, text) => {
	const element = [...document.querySelectorAll(selector)].find((e) => e.checkVisibility()
		&& (text === '' || (e.getAttribute('aria-label') ?? e.textContent).trim() === text));
	if (!element) return null;
	element.scrollIntoView({ block: 'nearest' });
	const { x, y, width, height } = element.getBoundingClientRect();
	const at = { x: x + width / 2, y: y + height / 2 };
	return element.contains(document.elementFromPoint(at.x, at.y)) ? at : null;
})`

// click waits for a visible element that matches the selector and has the text as
// its label or its content, and clicks it as a mouse does. Without a text the
// selector is enough.
func (p *chromePage) click(selector, text string) {
	p.t.Helper()
	at := p.hover(selector, text)
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		p.send("Input.dispatchMouseEvent", map[string]any{"type": kind, "x": at.X, "y": at.Y, "button": "left", "clickCount": 1}, nil)
	}
}

// hover moves the pointer to an element, found as by click, and returns where that
// is.
func (p *chromePage) hover(selector, text string) spot {
	p.t.Helper()
	at := p.point(selector, text)
	for {
		p.move(at)
		// The page may have changed on the way.
		now := p.point(selector, text)
		if now == at {
			return at
		}
		at = now
	}
}

// spot is a place in the window.
type spot struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// point waits for an element as click does and tells where it is.
func (p *chromePage) point(selector, text string) spot {
	p.t.Helper()
	call := findTarget + "(" + jsString(selector) + "," + jsString(text) + ")"
	p.until(fmt.Sprintf("%s with the text %q", selector, text), call)
	var at *spot
	p.eval(call, &at)
	if at == nil {
		p.t.Fatalf("%s with the text %q was there and is gone", selector, text)
	}
	return *at
}

// move moves the pointer.
func (p *chromePage) move(to spot) {
	p.t.Helper()
	p.send("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": to.X, "y": to.Y}, nil)
}

// write writes a text where the focus is.
func (p *chromePage) write(text string) {
	p.t.Helper()
	p.send("Input.insertText", map[string]any{"text": text}, nil)
}

// fill writes a text into the control that has the label, in the place of what is
// there.
func (p *chromePage) fill(label, text string) {
	p.t.Helper()
	p.click("label", label)
	p.eval("document.activeElement.select()", nil)
	p.write(text)
}

// chromeKeys has what the browser wants to know of a key that is no letter.
var chromeKeys = map[string]struct {
	code int
	text string
}{
	"Enter": {13, "\r"}, "Tab": {9, ""}, "Escape": {27, ""}, " ": {32, " "},
}

// press presses a key: Enter, Tab, Escape or the space bar.
func (p *chromePage) press(key string) {
	p.t.Helper()
	k, known := chromeKeys[key]
	if !known {
		p.t.Fatalf("the driver has no key %q", key)
	}
	code := key
	if key == " " {
		code = "Space"
	}
	for _, kind := range []string{"keyDown", "keyUp"} {
		params := map[string]any{"type": kind, "key": key, "code": code, "windowsVirtualKeyCode": k.code}
		if kind == "keyDown" && k.text != "" {
			params["text"] = k.text
		}
		p.send("Input.dispatchKeyEvent", params, nil)
	}
}

// look sets the size of the window and the color scheme of the system.
func (p *chromePage) look(width, height int, scheme string) {
	p.t.Helper()
	p.send("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false}, nil)
	p.send("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}}, nil)
}

// picture writes what the page looks like to a PNG file, all of it and not only
// what fits the window.
func (p *chromePage) picture(file string) {
	p.t.Helper()
	var shot struct {
		Data string `json:"data"`
	}
	p.send("Page.captureScreenshot", map[string]any{"format": "png", "captureBeyondViewport": true}, &shot)
	image, err := base64.StdEncoding.DecodeString(shot.Data)
	if err == nil {
		err = os.WriteFile(file, image, 0o600)
	}
	if err != nil {
		p.t.Fatalf("picture %s: %v", file, err)
	}
}

// quiet waits until the page has sent no request for a moment.
func (p *chromePage) quiet() {
	p.t.Helper()
	const moment = 300 * time.Millisecond
	count, since := -1, time.Now()
	wait.Until(p.t, chromePatience, "the page to stop asking", func() bool {
		if n := len(p.requests()); n != count {
			count, since = n, time.Now()
		}
		return time.Since(since) > moment
	})
}
