package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// entries returns metadata with n valid entries.
func entries(n int) map[string]string {
	m := make(map[string]string, n)
	for i := range n {
		m[fmt.Sprintf("key-%d", i)] = "v"
	}
	return m
}

// TestMetadataBounds holds both checks to the bounds at their edges. They
// differ in one thing: a client may ask for a reserved key and not set one.
func TestMetadataBounds(t *testing.T) {
	longest := strings.Repeat("k", maxMetadataKeyLength)
	for name, tc := range map[string]struct {
		metadata    map[string]string
		create      bool   // ValidateMetadata accepts it
		filter      bool   // ValidateMetadataFilter accepts it
		messageSays string // when one of them refuses it
	}{
		"none":                      {nil, true, true, ""},
		"empty":                     {map[string]string{}, true, true, ""},
		"16 entries":                {entries(16), true, true, ""},
		"17 entries":                {entries(17), false, false, "17 entries; at most 16"},
		"every allowed character":   {map[string]string{"Az09._:@+-": "v"}, true, true, ""},
		"starts with punctuation":   {map[string]string{"-dash": "v"}, true, true, ""},
		"key of one character":      {map[string]string{"k": "v"}, true, true, ""},
		"key of 64 characters":      {map[string]string{longest: "v"}, true, true, ""},
		"key of 65 characters":      {map[string]string{longest + "k": "v"}, false, false, "1-64 characters"},
		"empty key":                 {map[string]string{"": "v"}, false, false, `key ""`},
		"key with a space":          {map[string]string{"a b": "v"}, false, false, `key "a b"`},
		"key with a slash":          {map[string]string{"a/b": "v"}, false, false, `key "a/b"`},
		"key outside ASCII":         {map[string]string{"clé": "v"}, false, false, `key "clé"`},
		"empty value":               {map[string]string{"owner": ""}, true, true, ""},
		"any text as a value":       {map[string]string{"owner": "a b/ç\x00\n\"%"}, true, true, ""},
		"value of 256 bytes":        {map[string]string{"owner": strings.Repeat("é", 128)}, true, true, ""},
		"value of 257 bytes":        {map[string]string{"owner": strings.Repeat("é", 128) + "e"}, false, false, `value of "owner" (257 bytes`},
		"reserved key":              {map[string]string{"codeq.schedule": "v"}, false, true, `key "codeq.schedule" (keys that start with "codeq."`},
		"the bare prefix":           {map[string]string{"codeq.": "v"}, false, true, "reserved"},
		"the prefix without a dot":  {map[string]string{"codeq": "v", "codeq-kind": "v"}, true, true, ""},
		"the prefix in upper case":  {map[string]string{"CODEQ.x": "v"}, true, true, ""},
		"the prefix inside the key": {map[string]string{"my.codeq.x": "v"}, true, true, ""},
	} {
		for check, want := range map[string]struct {
			err error
			ok  bool
		}{
			"create": {ValidateMetadata(tc.metadata), tc.create},
			"filter": {ValidateMetadataFilter(tc.metadata), tc.filter},
		} {
			if want.ok {
				if want.err != nil {
					t.Errorf("%s, %s: %v, want it accepted", name, check, want.err)
				}
				continue
			}
			if !errors.Is(want.err, ErrInvalidRequest) || !strings.Contains(want.err.Error(), tc.messageSays) {
				t.Errorf("%s, %s: %v; want invalid_request with %q", name, check, want.err, tc.messageSays)
			}
		}
	}
}

// TestMetadataRefusalIsStable: a request with several mistakes gets the same
// answer every time, and one that sends a huge key does not get it back.
func TestMetadataRefusalIsStable(t *testing.T) {
	many := map[string]string{"z z": "v", "b b": "v", "a a": "v", "ok": strings.Repeat("v", 300)}
	for range 20 {
		if err := ValidateMetadata(many); err == nil || !strings.Contains(err.Error(), `key "a a"`) {
			t.Fatalf("refusal %v, want the first bad key every time", err)
		}
	}
	huge := ValidateMetadata(map[string]string{strings.Repeat("k", 1<<20): "v"})
	if huge == nil {
		t.Fatal("a key of 1 MiB was accepted")
	}
	if n := len(huge.Error()); n > 256 {
		t.Fatalf("a key of 1 MiB is answered with %d bytes", n)
	}
}

func TestTaskMetadataTravelsInTheContext(t *testing.T) {
	ctx := context.Background()
	if got := RequestedTaskMetadata(ctx); got != nil {
		t.Fatalf("a create without metadata has %v", got)
	}
	if WithTaskMetadata(ctx, nil) != ctx || WithTaskMetadata(ctx, map[string]string{}) != ctx {
		t.Fatal("metadata without an entry must leave the context as it is")
	}
	got := RequestedTaskMetadata(WithTaskMetadata(ctx, map[string]string{"owner": "billing"}))
	if len(got) != 1 || got["owner"] != "billing" {
		t.Fatalf("metadata %v, want the entry that was put in", got)
	}
}

func TestTaskTraceContextTravelsInTheContext(t *testing.T) {
	ctx := context.Background()
	if parent, state := TaskTraceContext(ctx); parent != "" || state != "" {
		t.Fatalf("a create without a trace has %q, %q", parent, state)
	}
	if WithTaskTraceContext(ctx, "", "vendor=value") != ctx {
		t.Fatal("a traceState without a traceParent is no trace context")
	}
	if parent, state := TaskTraceContext(WithTaskTraceContext(ctx, "parent", "state")); parent != "parent" || state != "state" {
		t.Fatalf("trace context %q, %q", parent, state)
	}
}
