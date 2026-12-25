package tasks

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

const (
	preciseJSONPayload = `{"n":9007199254740993}`
	nullJSONPayload    = `null`
)

func TestCanonicalPayloadPrecisionAndLegacyNormalization(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		preserve bool
		want     string
		invalid  bool
	}{
		{preciseJSONPayload, true, preciseJSONPayload, false},
		{preciseJSONPayload, false, `{"n":9007199254740992}`, false},
		{`[9223372036854775807,0.1234567890123456789,1e100]`, true, `[9223372036854775807,0.1234567890123456789,1e100]`, false},
		{` { "b":false, "a":[1] } `, true, `{"a":[1],"b":false}`, false},
		{nullJSONPayload, false, nullJSONPayload, false},
		{``, false, nullJSONPayload, false},
		{nullJSONPayload, true, ``, true},
		{`{} {}`, true, ``, true},
		{`{`, true, ``, true},
	} {
		got, err := canonicalPayload(json.RawMessage(tc.raw), tc.preserve)
		if (err != nil) != tc.invalid || got != tc.want {
			t.Errorf("raw=%s preserve=%v: got=%s err=%v", tc.raw, tc.preserve, got, err)
		}
	}
}

func FuzzCanonicalAbsolutePayload(f *testing.F) {
	for _, seed := range []string{`{"large":9007199254740993}`, `[0.1234567890123456789,9223372036854775807]`, `true`, `null`, `{`, `{} {}`} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 16384 {
			t.Skip()
		}
		canonical, err := canonicalPayload(json.RawMessage(raw), true)
		if err != nil {
			return
		}
		if !json.Valid([]byte(canonical)) {
			t.Fatal("decoder returned invalid JSON")
		}
		again, err := canonicalPayload(json.RawMessage(canonical), true)
		if err != nil || again != canonical {
			t.Fatal("normalization is not stable")
		}
	})
}

// TestBindJSONReturnsTheSizeOfTheBody: the size does not depend on whether the
// client announced it.
func TestBindJSONReturnsTheSizeOfTheBody(t *testing.T) {
	const announced, chunked = "with a Content-Length", "without one"
	bind := func(mode, body string) (int64, map[string]any, error) {
		reader := io.Reader(strings.NewReader(body))
		if mode == chunked {
			// Behind another reader the length is unknown, as in a chunked request.
			reader = io.MultiReader(reader)
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", reader)
		if (c.Request.ContentLength < 0) != (mode == chunked) {
			t.Fatalf("%s: Content-Length %d", mode, c.Request.ContentLength)
		}
		var req map[string]any
		size, err := bindJSON(c, &req)
		return size, req, err
	}
	text := strings.Repeat("x", 100_000)
	body := `{"payload":"` + text + `"}`
	for _, mode := range []string{announced, chunked} {
		if size, req, err := bind(mode, body); err != nil || size != int64(len(body)) || req["payload"] != text {
			t.Errorf("%s: size %d, %d keys, %v; want %d bytes decoded", mode, size, len(req), err, len(body))
		}
		for _, invalid := range []string{"", "{", body[:50_000]} {
			if _, _, err := bind(mode, invalid); err == nil {
				t.Errorf("%s: %d bytes of incomplete JSON accepted", mode, len(invalid))
			}
		}
	}
}
