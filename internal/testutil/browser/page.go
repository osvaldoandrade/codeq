//go:build browser

package browser

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// Page is one tab. It has cookies and storage of its own, like the only window of
// a browser in private mode.
type Page struct {
	tb      testing.TB
	browser *Browser
	session string

	mu         sync.Mutex
	requests   []string
	complaints []string
}

// Page opens a tab.
func (b *Browser) Page(tb testing.TB) *Page {
	tb.Helper()
	p := &Page{tb: tb, browser: b}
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
			tb.Fatal(err)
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

func (p *Page) send(method string, params, result any) {
	p.tb.Helper()
	if err := p.browser.send(p.session, method, params, result); err != nil {
		p.tb.Fatal(err)
	}
}

// hear notes the requests of the page and everything that went wrong in it.
func (p *Page) hear(event message) {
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
		p.requests = append(p.requests, said.Request.Method+" "+said.Request.URL)
	case "Runtime.exceptionThrown":
		p.complaints = append(p.complaints, said.Details.Text+" "+said.Details.Exception.Description)
	case "Log.entryAdded":
		// An answer with an error status is an entry too, and not a defect of
		// the page.
		if said.Entry.Source != "network" {
			p.complaints = append(p.complaints, fmt.Sprintf("%s %s: %s %s", said.Entry.Source, said.Entry.Level, said.Entry.Text, said.Entry.URL))
		}
	}
}

// Requests returns the method and the address of every request so far.
func (p *Page) Requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.requests...)
}

// Complaints returns the exceptions of the scripts and what the browser refused
// to do, for example because of the content security policy.
func (p *Page) Complaints() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.complaints...)
}

// Open goes to an address.
func (p *Page) Open(address string) {
	p.tb.Helper()
	var gone struct {
		Error string `json:"errorText"`
	}
	p.send("Page.navigate", map[string]any{"url": address}, &gone)
	if gone.Error != "" {
		p.tb.Fatalf("open %s: %s", address, gone.Error)
	}
	p.Until("the page to be loaded", `document.readyState === 'complete' && location.href !== 'about:blank'`)
}

// Eval runs an expression in the page and puts its value into result.
func (p *Page) Eval(expression string, result any) {
	p.tb.Helper()
	if err := p.eval(expression, result); err != nil {
		p.tb.Fatalf("%s: %v", expression, err)
	}
}

func (p *Page) eval(expression string, result any) error {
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

// Until waits until the condition, an expression, holds in the page. what names
// it in the failure, which also shows the text of the page.
func (p *Page) Until(what, condition string) {
	p.tb.Helper()
	var last error
	if wait.Poll(patience, func() bool {
		var holds bool
		// The page may be on its way to another address.
		last = p.eval("Boolean("+condition+")", &holds)
		return last == nil && holds
	}) {
		return
	}
	var text string
	_ = p.eval(`location.href + '\n' + document.body.innerText`, &text)
	p.tb.Fatalf("waited %s for %s (last error: %v). The page:\n%s\ncomplaints: %q", patience, what, last, text, p.Complaints())
}

// Shows waits until the page shows the text.
func (p *Page) Shows(text string) {
	p.tb.Helper()
	p.Until(fmt.Sprintf("the text %q", text), "document.body.innerText.includes("+quote(text)+")")
}

func quote(text string) string {
	encoded, _ := json.Marshal(text)
	return string(encoded)
}

// target finds a visible element by a selector and its label or its text, and
// tells where to click it: a point where nothing else is above it.
const target = `((selector, text) => {
	const element = [...document.querySelectorAll(selector)].find((e) => e.checkVisibility()
		&& (text === '' || (e.getAttribute('aria-label') ?? e.textContent).trim() === text));
	if (!element) return null;
	element.scrollIntoView({ block: 'nearest' });
	const { x, y, width, height } = element.getBoundingClientRect();
	const at = { x: x + width / 2, y: y + height / 2 };
	return element.contains(document.elementFromPoint(at.x, at.y)) ? at : null;
})`

// Click waits for a visible element that matches the selector and has the text as
// its label or its content, and clicks it as a mouse does. Without a text the
// selector is enough.
func (p *Page) Click(selector, text string) {
	p.tb.Helper()
	at := p.Point(selector, text)
	p.Move(at)
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		p.send("Input.dispatchMouseEvent", map[string]any{"type": kind, "x": at.X, "y": at.Y, "button": "left", "clickCount": 1}, nil)
	}
}

// Point is a place in the window.
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Point waits for an element as Click does and tells where it is.
func (p *Page) Point(selector, text string) Point {
	p.tb.Helper()
	call := target + "(" + quote(selector) + "," + quote(text) + ")"
	p.Until(fmt.Sprintf("%s with the text %q", selector, text), call)
	var at *Point
	p.Eval(call, &at)
	if at == nil {
		p.tb.Fatalf("%s with the text %q was there and is gone", selector, text)
	}
	return *at
}

// Move moves the pointer.
func (p *Page) Move(to Point) {
	p.tb.Helper()
	p.send("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": to.X, "y": to.Y}, nil)
}

// Type writes a text where the focus is.
func (p *Page) Type(text string) {
	p.tb.Helper()
	p.send("Input.insertText", map[string]any{"text": text}, nil)
}

// keys has what the browser wants to know of a key that is no letter.
var keys = map[string]struct {
	code int
	text string
}{
	"Enter": {13, "\r"}, "Tab": {9, ""}, "Escape": {27, ""}, " ": {32, " "},
}

// Press presses a key: Enter, Tab, Escape or the space bar.
func (p *Page) Press(key string) {
	p.tb.Helper()
	k, known := keys[key]
	if !known {
		p.tb.Fatalf("the driver has no key %q", key)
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

// Look sets the size of the window and the color scheme of the system.
func (p *Page) Look(width, height int, scheme string) {
	p.tb.Helper()
	p.send("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false}, nil)
	p.send("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": scheme}}}, nil)
}

// Picture writes what the page looks like to a PNG file, all of it and not only
// what fits the window.
func (p *Page) Picture(file string) {
	p.tb.Helper()
	var shot struct {
		Data string `json:"data"`
	}
	p.send("Page.captureScreenshot", map[string]any{"format": "png", "captureBeyondViewport": true}, &shot)
	image, err := base64.StdEncoding.DecodeString(shot.Data)
	if err == nil {
		err = os.WriteFile(file, image, 0o600)
	}
	if err != nil {
		p.tb.Fatalf("picture %s: %v", file, err)
	}
}

// Text returns the visible text of the first element that matches the selector.
func (p *Page) Text(selector string) string {
	p.tb.Helper()
	var text string
	p.Eval("document.querySelector("+quote(selector)+")?.innerText ?? ''", &text)
	return strings.TrimSpace(text)
}

// Quiet waits until the page has sent no request for a moment.
func (p *Page) Quiet() {
	p.tb.Helper()
	const moment = 300 * time.Millisecond
	count, since := -1, time.Now()
	wait.Until(p.tb, patience, "the page to stop asking", func() bool {
		if n := len(p.Requests()); n != count {
			count, since = n, time.Now()
		}
		return time.Since(since) > moment
	})
}
