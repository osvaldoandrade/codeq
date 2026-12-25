package tasks

import (
	"encoding/json"
	"testing"
)

func TestCanonicalPayload(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
		invalid   bool
	}{
		{raw: `{"n":9007199254740993}`, want: `{"n":9007199254740993}`},
		{raw: `[9223372036854775807,0.1234567890123456789,1.10,1e100,1e400]`, want: `[9223372036854775807,0.1234567890123456789,1.10,1e100,1e400]`},
		{raw: ` { "b":false, "a":[1] } `, want: `{"a":[1],"b":false}`},
		{raw: `null`, want: `null`},
		{raw: ``, want: `null`},
		{raw: `{} {}`, invalid: true},
		{raw: `{`, invalid: true},
		{raw: `[01]`, invalid: true},
	} {
		got, err := canonicalPayload(json.RawMessage(tc.raw))
		if (err != nil) != tc.invalid || got != tc.want {
			t.Errorf("raw=%s: got=%s err=%v", tc.raw, got, err)
		}
	}
}

func FuzzCanonicalPayload(f *testing.F) {
	for _, seed := range []string{`{"large":9007199254740993}`, `[0.1234567890123456789,9223372036854775807]`, `true`, `null`, `{`, `{} {}`} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 16384 {
			t.Skip()
		}
		canonical, err := canonicalPayload(json.RawMessage(raw))
		if err != nil {
			return
		}
		if !json.Valid([]byte(canonical)) {
			t.Fatal("decoder returned invalid JSON")
		}
		again, err := canonicalPayload(json.RawMessage(canonical))
		if err != nil || again != canonical {
			t.Fatal("normalization is not stable")
		}
	})
}
