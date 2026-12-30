package static

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestStaticValidator(t *testing.T) {
	raw := json.RawMessage(`{"token":"t-1","subject":"s-1","email":"e@local","scopes":["codeq:claim"],"eventTypes":["*"],"raw":{"role":"ADMIN"}}`)
	v, err := NewValidatorFromJSON(raw)
	if err != nil {
		t.Fatalf("NewValidatorFromJSON: %v", err)
	}

	claims, err := v.Validate("t-1")
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if claims.Subject != "s-1" {
		t.Fatalf("expected subject s-1, got %q", claims.Subject)
	}
	if claims.Email != "e@local" {
		t.Fatalf("expected email e@local, got %q", claims.Email)
	}
	if !claims.HasScope("codeq:claim") {
		t.Fatalf("expected scope present")
	}
	if len(claims.EventTypes) != 1 || claims.EventTypes[0] != "*" {
		t.Fatalf("expected wildcard eventTypes, got %v", claims.EventTypes)
	}

	if _, err := v.Validate("wrong"); err == nil {
		t.Fatalf("expected validation error for wrong token")
	}
}

func TestStaticValidator_StringConfig(t *testing.T) {
	raw := json.RawMessage(`"t-2"`)
	v, err := NewValidatorFromJSON(raw)
	if err != nil {
		t.Fatalf("NewValidatorFromJSON: %v", err)
	}
	if _, err := v.Validate("t-2"); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// TestEventTypesLeftOutAreNoClaim: claims.EventTypes is nil only for a
// configuration without the key. A key that is there is a list, which restricts
// the token, and an empty one restricts it to nothing.
func TestEventTypesLeftOutAreNoClaim(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		// list is false for a token without the claim.
		list bool
		want []string
	}{
		"the key is left out":       {`{"token":"t","scopes":["codeq:claim"]}`, false, nil},
		"a token and nothing else":  {`"t"`, false, nil},
		"an empty list":             {`{"token":"t","scopes":["codeq:claim"],"eventTypes":[]}`, true, []string{}},
		"null":                      {`{"token":"t","scopes":["codeq:claim"],"eventTypes":null}`, true, []string{}},
		"null under another case":   {`{"token":"t","scopes":["codeq:claim"],"EVENTTYPES":null}`, true, []string{}},
		"a list":                    {`{"token":"t","eventTypes":["render","*"]}`, true, []string{"render", "*"}},
		"a list of blanks":          {`{"token":"t","eventTypes":["", " "]}`, true, []string{"", " "}},
		"an empty list, then a key": {`{"token":"t","eventTypes":[],"subject":"s"}`, true, []string{}},
	} {
		v, err := NewValidatorFromJSON(json.RawMessage(tc.config))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// Every call returns the same: nothing turns one into the other later.
		for range 2 {
			claims, err := v.Validate("t")
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if (claims.EventTypes != nil) != tc.list || !slices.Equal(claims.EventTypes, tc.want) {
				t.Errorf("%s: the event types are %#v, want %#v", name, claims.EventTypes, tc.want)
			}
		}
	}
	// A value that is no list of strings is no configuration: the server does not
	// start with it, so it never reads as a token without the claim.
	for _, config := range []string{
		`{"token":"t","scopes":["codeq:claim"],"eventTypes":"render"}`,
		`{"token":"t","scopes":["codeq:claim"],"eventTypes":"*"}`,
		`{"token":"t","scopes":["codeq:claim"],"eventTypes":{}}`,
		`{"token":"t","scopes":["codeq:claim"],"eventTypes":[1]}`,
		`{"token":"t","scopes":["codeq:claim"],"eventTypes":true}`,
	} {
		if v, err := NewValidatorFromJSON(json.RawMessage(config)); err == nil {
			t.Errorf("%s: a validator %+v, want an error", config, v)
		}
	}
}
