//nolint:goconst,prealloc // the cases are a table.
package main

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	_ "crypto/sha256" // for the signatures
	_ "crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// An issuer that no server trusts.
const (
	someIssuer   = "https://issuer.example"
	someAudience = "codeq-worker"
	validClaims  = `{"iss":"https://issuer.example","aud":"codeq-worker","sub":"w1","exp":1792411500,"iat":1792411200,"scope":"codeq:claim","eventTypes":["render"]}`
)

// tokenTime is 1792411200, when the claims were issued.
var tokenTime = time.Unix(1_792_411_200, 0).UTC()

// keyOf makes the key of an issuer from a seed: the same each time, and worth nothing.
func keyOf(seed uint64) *rsa.PrivateKey {
	d := seeded(seed)
	prime := func() *big.Int {
		var digits []byte
		for range 16 {
			digits = binary.BigEndian.AppendUint64(digits, d.Uint64())
		}
		digits[0] |= 0xc0
		digits[127] |= 1
		n := new(big.Int).SetBytes(digits)
		for !n.ProbablyPrime(20) || new(big.Int).Mod(n, big.NewInt(65537)).Int64() == 1 {
			n.Add(n, big.NewInt(2))
		}
		return n
	}
	p, q := prime(), prime()
	one := big.NewInt(1)
	totient := new(big.Int).Mul(new(big.Int).Sub(p, one), new(big.Int).Sub(q, one))
	key := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: new(big.Int).Mul(p, q), E: 65537}, D: new(big.Int).ModInverse(big.NewInt(65537), totient), Primes: []*big.Int{p, q}}
	key.Precompute()
	if err := key.Validate(); err != nil {
		panic(err)
	}
	return key
}

// The keys of the issuer: the one in use, the one after it, and one that it never had.
var firstKey, secondKey, foreignKey = keyOf(71), keyOf(72), keyOf(73)

func base64URL(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }

// signed is a token with exactly these texts.
func signed(key *rsa.PrivateKey, hash crypto.Hash, header, claims string) string {
	text := base64URL(header) + "." + base64URL(claims)
	digest := hash.New()
	digest.Write([]byte(text))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, hash, digest.Sum(nil))
	if err != nil {
		panic(err)
	}
	return text + "." + base64URL(string(signature))
}

func issued(claims string) string {
	return signed(firstKey, crypto.SHA256, `{"alg":"RS256","kid":"k1","typ":"JWT"}`, claims)
}

// published is the document of an issuer with a key.
func published(key *rsa.PrivateKey, kid, more string) string {
	return fmt.Sprintf(`{"keys":[{"kty":"RSA","kid":%q,"n":%q,"e":"AQAB"%s}]}`, kid, base64URL(string(key.N.Bytes())), more)
}

// step is one token, the time, and how the issuer answers then.
type step struct {
	Token  string
	At     time.Time
	Status int
	Keys   string
}

func validate(steps ...step) question {
	text, err := json.Marshal(steps)
	if err != nil {
		panic(err)
	}
	return ask("token.validate", someIssuer, someAudience, string(text))
}

// signedTokenCases are about whole tokens and the keys of their issuer.
func signedTokenCases() []question {
	keys := published(firstKey, "k1", "")
	at := func(token string, now time.Time) question { return validate(step{token, now, 200, keys}) }
	var questions []question
	for _, token := range manyTokens() {
		questions = append(questions, at(token, tokenTime))
	}
	for _, after := range []time.Duration{-time.Hour, 299 * time.Second, 300*time.Second - 1, 300 * time.Second, 300*time.Second + 1, 301 * time.Second} {
		questions = append(questions, at(issued(validClaims), tokenTime.Add(after)), at(issued(strings.Replace(validClaims, `"iat"`, `"nbf":1792411500,"iat"`, 1)), tokenTime.Add(after)), at(issued(strings.Replace(validClaims, `1792411500`, `1792411500.75`, 1)), tokenTime.Add(after)))
	}
	for _, more := range []string{`,"alg":"RS256"`, `,"alg":"RS512"`, `,"use":"enc"`} {
		questions = append(questions, validate(step{issued(validClaims), tokenTime, 200, published(firstKey, "k1", more)}))
	}
	for _, other := range [][2]string{{"", someAudience}, {someIssuer, ""}, {someIssuer + "/", someAudience}, {someIssuer, "codeq-producer"}} {
		questions = append(questions, ask("token.validate", other[0], other[1], `[]`))
	}
	return append(questions, rotations()...)
}

// manyTokens are tokens that differ from a valid one in one thing each.
func manyTokens() []string {
	valid := issued(validClaims)
	parts := strings.Split(valid, ".")
	header := func(text string) string { return signed(firstKey, crypto.SHA256, text, validClaims) }
	tokens := []string{
		valid, "", "a", "a.b", "a.b.c", valid + ".x", valid + ".", "." + parts[1] + "." + parts[2], parts[0] + ".." + parts[2], parts[0] + "." + parts[1] + ".", valid + "=", valid[:len(valid)-1], valid + "\n", " " + valid, "Bearer " + valid,
		parts[0] + "." + parts[1] + "==." + parts[2], parts[0] + "." + base64URL(validClaims+" ") + "." + parts[2], strings.Repeat("a", 64<<10), strings.Repeat("a", 64<<10+1),
		signed(firstKey, crypto.SHA384, `{"alg":"RS384","kid":"k1"}`, validClaims), signed(firstKey, crypto.SHA512, `{"alg":"RS512","kid":"k1"}`, validClaims), signed(firstKey, crypto.SHA512, `{"alg":"RS256","kid":"k1"}`, validClaims),
		signed(foreignKey, crypto.SHA256, `{"alg":"RS256","kid":"k1"}`, validClaims), signed(foreignKey, crypto.SHA256, `{"alg":"RS256","kid":"k9"}`, validClaims), signed(foreignKey, crypto.SHA256, `{"alg":"RS256","kid":"k9"}`, strings.Replace(validClaims, `1792411200`, `1792411000`, 1)),
		header(`{"alg":"RS256"}`), header(`{"alg":"RS256","kid":""}`), header(`{"alg":"RS256","kid":5}`), header(`{"alg":"RS256","kid":"K1"}`), header(`{"kid":"k1"}`), header(`{"alg":"rs256","kid":"k1"}`), header(`{"alg":"PS256","kid":"k1"}`), header(`{"alg":"ES256","kid":"k1"}`), header(`{"alg":5,"kid":"k1"}`), header(`{"alg":"none","kid":"k1"}`),
		header(`{"alg":"RS256","kid":"k1","crit":["exp"]}`), header(`{"alg":"RS256","kid":"k1","typ":"at+jwt"}`), header(`{"alg":"RS256","kid":"k1"} x`), header(`[]`), header(`{"alg":"none","alg":"RS256","kid":"k1"}`),
		base64URL(`{"alg":"none","kid":"k1"}`) + "." + parts[1] + ".", withSecret(`{"alg":"HS256","kid":"k1"}`, validClaims),
	}
	for _, change := range claimChanges {
		tokens = append(tokens, issued(strings.Replace(validClaims, change[0], change[1], 1)))
	}
	return append(tokens, issued(`{}`), issued(`[]`), issued(`null`), issued(``), issued(validClaims+` x`), issued(validClaims+`{}`))
}

// withSecret signs with the public key as if it were a secret.
func withSecret(header, claims string) string {
	text := base64URL(header) + "." + base64URL(claims)
	mac := hmac.New(crypto.SHA256.New, firstKey.N.Bytes())
	mac.Write([]byte(text))
	return text + "." + base64URL(string(mac.Sum(nil)))
}

// claimChanges are a claim of a valid token and what takes its place.
var claimChanges = [][2]string{
	{`"iss":"https://issuer.example",`, ``},
	{`https://issuer.example`, `https://issuer.example/`},
	{`https://issuer.example`, `HTTPS://issuer.example`},
	{`"https://issuer.example"`, `5`},
	{`"https://issuer.example"`, `null`},
	{`"https://issuer.example"`, `["https://issuer.example"]`},
	{`"aud":"codeq-worker",`, ``},
	{`"codeq-worker"`, `"codeq-producer"`},
	{`"codeq-worker"`, `["codeq-producer","codeq-worker"]`},
	{`"codeq-worker"`, `["codeq-producer"]`},
	{`"codeq-worker"`, `[]`},
	{`"codeq-worker"`, `["codeq-worker",5]`},
	{`"codeq-worker"`, `5`},
	{`"codeq-worker"`, `""`},
	{`"codeq-worker"`, `null`},
	{`"exp":1792411500,`, ``},
	{`1792411500`, `"1792411500"`},
	{`1792411500`, `null`},
	{`1792411500`, `0`},
	{`1792411500`, `-1`},
	{`1792411500`, `1.7924115e9`},
	{`1792411500`, `1792411200.5`},
	{`1792411500`, `1792411201`},
	{`"exp":1792411500`, `"exp":1,"exp":1792411500`},
	{`"exp":1792411500`, `"exp":1792411500,"exp":1`},
	{`"exp"`, `"EXP"`},
	{`"iat":1792411200`, `"iat":"x"`},
	{`"iat":1792411200`, `"iat":1792419999`},
	{`"iat":1792411200`, `"nbf":"x"`},
	{`"iat":1792411200`, `"nbf":null`},
	{`"iat":1792411200`, `"nbf":1792411201`},
	{`"iat":1792411200`, `"nbf":1792411200.9`},
	{`"sub":"w1"`, `"sub":5`},
	{`"sub":"w1"`, `"sub":"\u0077\ud83d1"`},
	{`"sub":"w1"`, "\"sub\":\"\xff\""},
	{`"sub":"w1"`, `"more":{"n":12345678901234567890}`},
}

// rotations are series of tokens while the issuer changes its keys or does not answer.
func rotations() []question {
	first, second := issued(validClaims), signed(secondKey, crypto.SHA256, `{"alg":"RS256","kid":"k2"}`, validClaims)
	long := strings.Replace(validClaims, "1792411500", "1792499999", 1)
	old, foreign := issued(long), signed(foreignKey, crypto.SHA256, `{"alg":"RS256","kid":"k9"}`, strings.Replace(long, "1792411200", "1792411000", 1))
	before, after := published(firstKey, "k1", ""), published(secondKey, "k2", "")
	at := func(seconds float64, token string, status int, keys string) step {
		return step{token, tokenTime.Add(time.Duration(seconds * float64(time.Second))), status, keys}
	}
	questions := []question{
		// A new key is seen with the next time that the keys are asked for.
		validate(at(0, first, 200, before), at(1, second, 200, after), at(29.999, second, 200, after), at(30, second, 200, after), at(31, first, 200, after)),
		// Only a token that was issued since the keys came may have a key that they lack.
		validate(at(6, first, 200, before), at(7, second, 200, before), at(40, second, 200, before), at(45, foreign, 200, before)),
		validate(at(0, old, 200, before), at(4, signed(foreignKey, crypto.SHA256, `{"alg":"RS256","kid":"k9"}`, strings.Replace(long, "1792411200", "1792411195", 1)), 200, before), at(4, signed(foreignKey, crypto.SHA256, `{"alg":"RS256","kid":"k9"}`, strings.Replace(long, "1792411200", "1792411194", 1)), 200, before), at(4, signed(foreignKey, crypto.SHA256, `{"alg":"RS256","kid":"k9"}`, strings.Replace(long, "1792411200", "1792411209", 1)), 200, before), at(4, signed(foreignKey, crypto.SHA256, `{"alg":"RS256","kid":"k9"}`, strings.Replace(long, "1792411200", "1792411210", 1)), 200, before)),
		// Keys are asked for again after five minutes, waited for after six and gone after fifteen.
		validate(at(0, old, 200, before), at(299.999, old, 200, before), at(300, old, 200, before), at(301, old, 200, before)),
		validate(at(0, old, 200, before), at(359.999, old, 0, ""), at(360, old, 0, ""), at(390, old, 0, ""), at(900, old, 0, ""), at(900.001, old, 0, ""), at(931, old, 200, before)),
		validate(at(0, old, 200, before), at(300, old, 200, after), at(301, old, 200, after)),
		validate(at(0, old, 200, before), at(360, old, 200, after)),
		// Tokens before there are keys.
		validate(at(0, old, 0, ""), at(10, old, 200, before), at(30, old, 200, before)),
		validate(at(0, `a.b.c`, 200, before), at(0, issued(strings.Replace(validClaims, "codeq-worker", "x", 1)), 200, before)),
	}
	for _, answer := range []step{{Status: 500, Keys: before}, {Status: 204, Keys: before}, {Status: 200}, {Status: 200, Keys: `{"keys":[]}`}, {Status: 200, Keys: `{"keys":null}`}, {Status: 200, Keys: before + "x"}, {Status: 200, Keys: strings.Replace(before, `[`, `[{"kid":"k1"},`, 1)}} {
		questions = append(questions, validate(at(0, old, answer.Status, answer.Keys), at(29, old, 200, before), at(30, old, 200, before), at(390, old, answer.Status, answer.Keys), at(391, old, answer.Status, answer.Keys)))
	}
	return questions
}
