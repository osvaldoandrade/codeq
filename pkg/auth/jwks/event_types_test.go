package jwks

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// Claims.EventTypes is nil for a token without the claim eventTypes and a list
// for every token that has it, whatever the value of the claim. A token without
// the claim is not restricted to a list, so a claim that the validator cannot
// read must never come out as nil.

// eventTypeClaims are the values a token can carry in eventTypes, each as the
// JSON of the claim, with the list the validator reads in it.
var eventTypeClaims = map[string]struct {
	json string
	want []string
}{
	"a list of commands":              {`["render","export"]`, []string{"render", "export"}},
	"the wildcard":                    {`["*"]`, []string{"*"}},
	"an empty list":                   {`[]`, []string{}},
	"a list of blanks":                {`[""," "]`, []string{"", " "}},
	"a string in place of a list":     {`"render"`, []string{}},
	"the wildcard as a string":        {`"*"`, []string{}},
	"null":                            {`null`, []string{}},
	"a number":                        {`7`, []string{}},
	"true":                            {`true`, []string{}},
	"an object":                       {`{"render":true}`, []string{}},
	"a list of numbers":               {`[1,2]`, []string{}},
	"a list of lists":                 {`[["render"]]`, []string{}},
	"a command next to what is none":  {`["render",7,null,["export"],{"a":"b"}]`, []string{"render"}},
	"the wildcard inside another one": {`[["*"]]`, []string{}},
}

func TestATokenWithEventTypesNeverReadsAsOneWithout(t *testing.T) {
	for name, tc := range eventTypeClaims {
		claims := jwt.MapClaims{}
		if err := json.Unmarshal([]byte(`{"sub":"w","scope":"codeq:claim","eventTypes":`+tc.json+`}`), &claims); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := buildClaims(claims).EventTypes
		if got == nil {
			t.Errorf("%s: the event types are nil, as for a token without the claim", name)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: the event types are %q, want %q", name, got, tc.want)
		}
	}
	// Only a token without the key has none. The name of a claim is exact.
	for name, payload := range map[string]string{
		"no such claim":       `{"sub":"w","scope":"codeq:claim"}`,
		"another spelling":    `{"sub":"w","EventTypes":["render"],"event_types":["render"],"eventtypes":["render"]}`,
		"a claim inside one":  `{"sub":"w","claims":{"eventTypes":["render"]}}`,
		"nothing in the body": `{}`,
	} {
		claims := jwt.MapClaims{}
		if err := json.Unmarshal([]byte(payload), &claims); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := buildClaims(claims).EventTypes; got != nil {
			t.Errorf("%s: the event types are %q, want nil", name, got)
		}
	}
}

// TestTheValidatorKeepsEventTypesAndTheirAbsenceApart is the same through a
// signed token: what the validator returns for it.
func TestTheValidatorKeepsEventTypesAndTheirAbsenceApart(t *testing.T) {
	keys := testKeys(t)
	h := newHarness(t)
	h.jwks.set(serveKeys, jwkFor("k1", &keys[0].PublicKey))
	sign := func(eventTypes json.RawMessage) string {
		claims := claimsAt(testIssuer, testAudience, h.clock.Now())
		claims["scope"] = "codeq:claim codeq:result"
		if eventTypes != nil {
			claims["eventTypes"] = eventTypes
		}
		return signToken(t, keys[0], "k1", claims)
	}

	without, err := h.v.Validate(sign(nil))
	if err != nil {
		t.Fatalf("a token without eventTypes: %v", err)
	}
	if without.EventTypes != nil {
		t.Errorf("a token without eventTypes has the event types %q, want nil", without.EventTypes)
	}
	if _, has := without.Raw["eventTypes"]; has {
		t.Error("the token without eventTypes has the claim")
	}
	for name, tc := range eventTypeClaims {
		claims, err := h.v.Validate(sign(json.RawMessage(tc.json)))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if claims.EventTypes == nil || !slices.Equal(claims.EventTypes, tc.want) {
			t.Errorf("%s: the event types are %#v, want the list %q", name, claims.EventTypes, tc.want)
		}
		if !slices.Equal(claims.Scopes, without.Scopes) {
			t.Errorf("%s: the scopes are %q, want %q", name, claims.Scopes, without.Scopes)
		}
	}
}
