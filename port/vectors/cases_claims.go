//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"fmt"
	"strings"
)

// Claims of tokens that the other cases vary.
const (
	publishClaims   = `{"sub":"codefoundry:workload:w1","tid":"acme","aud":"codeq-producer","scope":"codeq:publish","eventTypes":["orders"],"iat":1792411200,"exp":1792411500,"codeq_binding":{"uid":"u1","generation":3,"policy":"Publish","topicId":"acme.orders"}}`
	subscribeClaims = `{"sub":"codefoundry:workload:w1","tid":"acme","aud":["codeq-worker"],"scope":"codeq:claim codeq:heartbeat codeq:abandon codeq:nack codeq:result","eventTypes":["orders"],"iat":1792411200,"exp":1792411500,"codeq_binding":{"uid":"u1","generation":3,"policy":"Subscribe","topicId":"acme.orders"}}`
	bindingTime     = "2026-10-19T12:00:00Z"
)

// someClaims are claims of tokens of every kind, and with claims of the wrong type.
func someClaims() []string {
	claims := []string{
		`{}`, `{"sub":"acme"}`, `{"sub":" acme "}`, `{"sub":"Acme"}`, `{"sub":""}`, `{"sub":5}`, `{"sub":null}`, `{"sub":"payments","tid":"payments","tenantId":"payments"}`, `{"sub":"fallback","tid":"payments","tenantId":"analytics"}`, `{"sub":"single-tenant"}`,
		`{"sub":"w1","tid":"acme","email":"w1@acme.example","iss":"https://issuer.example","aud":"codeq-worker","scope":"codeq:claim  codeq:result","exp":1792411500,"iat":1792411200.5}`, `{"sub":"w1","tid":"acme","aud":["a","b"],"scope":["codeq:claim"],"exp":"1792411500"}`, `{"sub":"w1","tid":"acme","aud":[1],"exp":-1,"iat":0}`, `{"sub":"w1","aud":5,"exp":1e15}`, `{"sub":"w1","exp":1792411500.999999999}`,
		`{"sub":"w1","tid":"acme","eventTypes":["render","parse"]}`, `{"sub":"w1","tid":"acme","eventTypes":["*"]}`, `{"sub":"w1","tid":"acme","eventTypes":["*","cf-build"]}`, `{"sub":"w1","tid":"acme","eventTypes":[]}`, `{"sub":"w1","tid":"acme","eventTypes":null}`, `{"sub":"w1","tid":"acme","eventTypes":"render"}`, `{"sub":"w1","tid":"acme","eventTypes":["render",5,null,"","RENDER"," parse "]}`,
		`{"sub":"w1","tid":"acme","eventTypes":["render"],"scope":"codeq:claim"}`, `{"sub":"w1","tid":"acme","eventTypes":["cf-build"],"scope":"codeq:claim codeq:result"}`, `{"sub":"w1","tid":"acme","scope":"codeq:admin"}`, `{"sub":"w1","tid":"acme","scope":"codeq:admin","eventTypes":["*"]}`, `{"sub":"w1","tid":"acme","scope":"codeq:tasks:cancel"}`, `{"sub":"w1","tid":"acme","scope":"\tcodeq:claim\n\u00a0codeq:nack\u0085x"}`,
		`{"sub":"root","tid":"acme","role":"ADMIN"}`, `{"sub":"root","tid":"acme","role":"admin"}`, `{"sub":"root","tid":"acme","role":" ADMIN "}`, `{"sub":"root","tid":"acme","role":5}`, `{"sub":"root","tid":"acme","roles":["ADMIN"]}`, `{"sub":"root","tid":"acme","topic_controller":true}`, `{"sub":"root","tid":"acme","tenant_epoch":2}`, `{"sub":"w1","tid":"acme","scope":"codeq:publish"}`, `{"sub":"w1","tid":"acme","codeq_binding":null}`,
		publishClaims, subscribeClaims,
	}
	for _, name := range []string{"tid", "tenantId", "tenant_id", "organizationId", "organization_id", "TID", "orgId"} {
		for _, value := range []string{`"acme"`, `" acme "`, `"Acme"`, `""`, `"a"`, `5`, `null`, `["acme"]`, `"` + repeated(63) + `"`, `"` + repeated(64) + `"`} {
			claims = append(claims, fmt.Sprintf(`{"sub":"other",%q:%s}`, name, value))
		}
		claims = append(claims, fmt.Sprintf(`{"tid":"acme",%q:"beta"}`, "x"+name), fmt.Sprintf(`{"organization_id":"beta",%q:"acme"}`, name))
	}
	return claims
}

func tokenCases() []question {
	commands := []any{someCommand, "RENDER", "parse", "cf-build", "CF-build", ""}
	questions := fuzzSeeds()["FuzzResolveTenantID"]
	for _, claims := range someClaims() {
		for _, op := range []string{"token.claims", "token.tenant", "token.role", "token.worker", "token.stream"} {
			questions = append(questions, ask(op, claims))
		}
		questions = append(questions, ask("token.grant", append([]any{claims}, commands...)...), ask("token.binding", claims, bindingTime))
	}
	for _, grant := range []string{`null`, `[]`, `["*"]`, `["render"]`, `["render","cf-build"]`, `["*","cf-build"]`, `["Render"," parse "]`, `["cf-*"]`, `["","render","render"]`} {
		questions = append(questions, ask("grant.of", append([]any{grant}, commands...)...), ask("grant.for_claim", grant), ask("grant.for_claim", grant, someCommand), ask("grant.for_claim", grant, "cf-build", "parse"), ask("grant.for_claim", append([]any{grant}, commands...)...))
	}
	return concat(questions, bindingCases(), staticCases(), keySetCases(), signedTokenCases())
}

// changes are a claim of a binding token and what takes its place.
var changes = [][2]string{
	{`"uid":"u1"`, `"uid":""`},
	{`"uid":"u1"`, `"uid":5`},
	{`"uid":"u1"`, `"uid":"a b"`},
	{`"uid":"u1"`, `"uid":"a\u0085"`},
	{`"uid":"u1"`, `"uid":"é"`},
	{`"uid":"u1",`, ``},
	{`"uid":"u1"`, `"uid":"u1","more":1`},
	{`"uid":"u1"`, `"UID":"u1"`},
	{`"uid":"u1"`, `"uid":"` + repeated(128) + `"`},
	{`"uid":"u1"`, `"uid":"` + repeated(129) + `"`},
	{`"generation":3`, `"generation":0`},
	{`"generation":3`, `"generation":1`},
	{`"generation":3`, `"generation":1.5`},
	{`"generation":3`, `"generation":3.0`},
	{`"generation":3`, `"generation":"3"`},
	{`"generation":3`, `"generation":9007199254740992`},
	{`"generation":3`, `"generation":9007199254740993`},
	{`"generation":3`, `"generation":9007199254740994`},
	{`"generation":3`, `"generation":-1`},
	{`"topicId":"acme.orders"`, `"topicId":"acme.Orders"`},
	{`"topicId":"acme.orders"`, `"topicId":"other.orders"`},
	{`"topicId":"acme.orders"`, `"topicId":null`},
	{`"tid":"acme"`, `"tid":"other"`},
	{`"tid":"acme"`, `"tid":" acme"`},
	{`"tid":"acme"`, `"tenantId":"acme"`},
	{`"tid":"acme"`, `"tid":"acme","tenantId":"acme"`},
	{`"tid":"acme",`, ``},
	{`["orders"]`, `["orders","x"]`},
	{`["orders"]`, `["orders",5]`},
	{`["orders"]`, `"orders"`},
	{`["orders"]`, `[]`},
	{`["orders"]`, `["*"]`},
	{`["orders"]`, `["Orders"]`},
	{`"exp":1792411500`, `"exp":1792411501`},
	{`"exp":1792411500`, `"exp":1792411200`},
	{`"exp":1792411500`, `"exp":"x"`},
	{`"exp":1792411500`, `"exp":1792411500.9`},
	{`,"exp":1792411500`, ``},
	{`"iat":1792411200,`, ``},
	{`"sub":"codefoundry:workload:w1"`, `"sub":"w1"`},
	{`"sub":"codefoundry:workload:w1"`, `"sub":"codefoundry:workload:"`},
	{`"sub":"codefoundry:workload:w1"`, `"sub":"codefoundry:workload:a b"`},
	{`"sub":"codefoundry:workload:w1"`, `"sub":"codefoundry:workload:` + repeated(491) + `"`},
	{`"sub":"codefoundry:workload:w1"`, `"sub":"codefoundry:workload:` + repeated(492) + `"`},
	{`"sub":`, `"role":"x","sub":`},
	{`"sub":`, `"tenant_epoch":1,"sub":`},
	{`"sub":`, `"topic_controller":false,"sub":`},
	{`"Publish"`, `"publish"`},
	{`"Publish"`, `"Subscribe"`},
	{`"aud":"codeq-producer"`, `"aud":["codeq-producer"]`},
	{`"aud":"codeq-producer"`, `"aud":["codeq-producer","codeq-worker"]`},
	{`"aud":"codeq-producer"`, `"aud":"codeq-worker"`},
	{`"scope":"codeq:publish"`, `"scope":"codeq:publish codeq:publish"`},
	{`"scope":"codeq:publish"`, `"scope":"codeq:publish codeq:claim"`},
	{`"scope":"codeq:publish"`, `"scope":" codeq:publish "`},
	{`"scope":"codeq:publish"`, `"scope":["codeq:publish"]`},
	{`"codeq_binding":{`, `"codeq_binding":5,"x":{`},
	{`"codeq_binding":{`, `"x":{`},
}

func bindingCases() []question {
	var questions []question
	for _, change := range changes {
		changed := strings.Replace(publishClaims, change[0], change[1], 1)
		questions = append(questions, ask("token.binding", changed, bindingTime), ask("token.role", changed), ask("token.stream", changed))
	}
	for _, now := range []string{"2026-10-19T11:58:59.999999999Z", "2026-10-19T11:59:00Z", "2026-10-19T12:06:00Z", "2026-10-19T12:06:00.000000001Z", "2030-01-01T00:00:00Z"} {
		questions = append(questions, ask("token.binding", publishClaims, now), ask("token.binding", subscribeClaims, now))
	}
	return questions
}

func staticCases() []question {
	configs := []string{
		``, ` `, `"dev"`, `" dev "`, `""`, `"\ud83d"`, `{}`, `{"token":"dev"}`, `{"token":" dev ","subject":" acme ","email":"a@b","scopes":["codeq:claim"],"eventTypes":["render"],"raw":{"tid":"acme","n":1.50}}`, `{"Token":"dev"}`, `{"token":"dev","eventTypes":null}`, `{"token":"dev","eventTypes":[]}`, `{"token":"dev","eventTypes":"*"}`, `{"token":"dev","unknown":1}`, `{"token":5}`, `[]`, `null`, `{"token":"dev"} x`, `dev`, `{"token":"dev","token":"other"}`,
	}
	var questions []question
	for _, config := range configs {
		questions = append(questions, ask("token.static", config, "dev"))
	}
	return append(questions, ask("token.static", `"dev"`, " dev\n"), ask("token.static", `"dev"`, "Dev"), ask("token.static", `"dev"`, ""))
}

// keySetCases are documents with the public keys of an issuer. The modulus is no secret,
// and no key at all: the digits of a counter.
func keySetCases() []question {
	modulus := strings.Repeat("AQIDBAUGBwgJCgsMDQ4P", 18)[:342] + "w"
	key := func(more string) string {
		return fmt.Sprintf(`{"kty":"RSA","kid":"k1","n":%q,"e":"AQAB"%s}`, modulus, more)
	}
	set := func(keys ...string) string { return `{"keys":[` + strings.Join(keys, ",") + `]}` }
	return each("token.keys", ``, `{}`, `[]`, `null`, `{"keys":null}`, set(), set(key("")), set(key(`,"alg":"RS256","use":"sig"`)), set(key(`,"alg":"RS512"`)), set(key(`,"alg":"ES256"`)), set(key(`,"alg":"HS256"`)), set(key(`,"alg":"none"`)), set(key(`,"use":"enc"`)), set(key(`,"key_ops":["verify"]`)), set(key(`,"key_ops":["sign"]`)),
		set(key(""), key(`,"alg":"RS256"`)), set(strings.Replace(key(""), "k1", "k0", 1), key("")), set(strings.Replace(key(""), `"k1"`, `""`, 1)), set(strings.Replace(key(""), `"RSA"`, `"EC"`, 1)), set(strings.Replace(key(""), `"RSA"`, `"oct"`, 1), key("")), set(strings.Replace(key(""), "AQAB", "Aw", 1)), set(strings.Replace(key(""), "AQAB", "AA", 1)), set(strings.Replace(key(""), "AQAB", "Ag", 1)), set(strings.Replace(key(""), "AQAB", "AAEAAQ", 1)), set(strings.Replace(key(""), "AQAB", "", 1)), set(strings.Replace(key(""), "AQAB", "!", 1)), set(strings.Replace(key(""), "AQAB", "AQAB==", 1)), set(strings.Replace(key(""), "AQAB", "_____________w", 1)),
		set(`{"kty":"RSA","kid":"short","n":"AQAB","e":"AQAB"}`), set(`{"kty":"RSA","kid":"none"}`), set("5"), set(key(""))+"x")
}
