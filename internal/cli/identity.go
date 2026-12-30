package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"text/template"
	"time"
)

const (
	// identityIn is how long the identity service may take to answer.
	identityIn = 30 * time.Second
	// identityAnswer is how much of its answer is read.
	identityAnswer = 1 << 20

	contentJSON = "application/json"

	// keyHeader is the header that the identity service takes its API key from. It refuses a
	// request with the key in the query.
	keyHeader = "X-API-Key"
)

// authConfig says how to get a token from the identity service. It is a part of a profile.
type authConfig struct {
	Login    loginConfig    `yaml:"login"`
	Exchange exchangeConfig `yaml:"exchange"`
}

type loginConfig struct {
	URLTemplate  string            `yaml:"urlTemplate"`
	Method       string            `yaml:"method"`
	Headers      map[string]string `yaml:"headers"`
	BodyTemplate string            `yaml:"bodyTemplate"`
	ContentType  string            `yaml:"contentType"`
	TokenPath    string            `yaml:"tokenPath"`
}

type exchangeConfig struct {
	URLTemplate string            `yaml:"urlTemplate"`
	Method      string            `yaml:"method"`
	Headers     map[string]string `yaml:"headers"`
	ContentType string            `yaml:"contentType"`
	TokenPath   string            `yaml:"tokenPath"`

	// Request fields for Tikti token exchange.
	Audience string   `yaml:"audience"`
	TenantID string   `yaml:"tenantId"`
	Scopes   []string `yaml:"scopes"`
}

// moved returns the settings for an identity service that was at the address before and is
// at base now. A profile keeps the URLs whole.
func (c authConfig) moved(base, before string) authConfig {
	base, before = strings.TrimRight(base, "/"), strings.TrimRight(before, "/")
	if base == "" || before == "" {
		return c
	}
	for _, target := range []*string{&c.Login.URLTemplate, &c.Exchange.URLTemplate} {
		if route, there := strings.CutPrefix(*target, before+"/"); there {
			*target = base + "/" + route
		}
	}
	return c
}

// withDefaults returns the settings with the usual routes at base for a request that has
// none. The API key goes to them in a header.
func (c authConfig) withDefaults(base string) authConfig {
	base = strings.TrimRight(base, "/")
	if c.Login.URLTemplate == "" && base != "" {
		c.Login = loginConfig{
			URLTemplate:  base + "/signInWithPassword",
			Method:       http.MethodPost,
			Headers:      map[string]string{keyHeader: "{{apiKey}}"},
			ContentType:  contentJSON,
			TokenPath:    "idToken",
			BodyTemplate: `{"email":"{{email}}","password":"{{password}}"}`,
		}
	}
	if c.Exchange.URLTemplate == "" && base != "" {
		c.Exchange = exchangeConfig{
			URLTemplate: base + "/token/exchange",
			Method:      http.MethodPost,
			Headers:     map[string]string{keyHeader: "{{apiKey}}"},
			ContentType: contentJSON,
			TokenPath:   "accessToken",
			Audience:    defaultIdentityAudience,
		}
	}
	return c
}

// identity is an identity service, and who asks it for a token.
type identity struct{ base, apiKey string }

// login returns the token for an email address and a password.
func (i identity) login(ctx context.Context, cfg loginConfig, email, password string) (string, error) {
	r := tokenRequest{
		what: nameLogin, base: i.base, flag: "--login-url", method: cfg.Method,
		contentType: firstNonEmpty(cfg.ContentType, contentJSON), tokenPath: firstNonEmpty(cfg.TokenPath, "idToken"),
	}
	vars := map[string]string{"email": email, "password": password, "apiKey": i.apiKey, "iamBaseUrl": strings.TrimRight(i.base, "/")}
	var err error
	if r.url, err = renderTemplate(cfg.URLTemplate, vars); err != nil {
		return "", err
	}
	if r.headers, err = renderHeaders(cfg.Headers, vars); err != nil {
		return "", err
	}
	if strings.HasPrefix(r.contentType, contentJSON) {
		for name, value := range vars {
			vars[name] = inJSON(value)
		}
	}
	body, err := renderTemplate(cfg.BodyTemplate, vars)
	if err != nil {
		return "", err
	}
	r.body = []byte(body)
	return r.send(ctx)
}

// inJSON returns a text as it stands between the quotes of a JSON string.
func inJSON(s string) string {
	var quoted strings.Builder
	encoder := json.NewEncoder(&quoted)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(s) // a string has a JSON
	return strings.TrimSuffix(strings.TrimPrefix(quoted.String(), `"`), "\"\n")
}

// exchange returns the token for codeQ that belongs to the one of a login.
func (i identity) exchange(ctx context.Context, cfg exchangeConfig, idToken string) (string, error) {
	vars := map[string]string{"apiKey": i.apiKey, "iamBaseUrl": strings.TrimRight(i.base, "/")}
	target, err := renderTemplate(cfg.URLTemplate, vars)
	if err != nil {
		return "", err
	}
	headers, err := renderHeaders(cfg.Headers, vars)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(struct {
		IDToken  string   `json:"idToken"`
		Audience string   `json:"audience,omitempty"`
		TenantID string   `json:"tenantId,omitempty"`
		Scopes   []string `json:"scopes,omitempty"`
	}{idToken, strings.TrimSpace(cfg.Audience), strings.TrimSpace(cfg.TenantID), withoutBlanks(cfg.Scopes)})
	if err != nil {
		return "", err
	}
	return tokenRequest{
		what: "token exchange", base: i.base, flag: "--exchange-url", method: cfg.Method, url: target, headers: headers, body: body,
		contentType: firstNonEmpty(cfg.ContentType, contentJSON), tokenPath: firstNonEmpty(cfg.TokenPath, "accessToken"),
	}.send(ctx)
}

// tokenRequest is a request to an identity service that answers with a token.
type tokenRequest struct {
	what string
	// base is the address of the service, and flag the one that names another URL for this
	// request.
	base, flag                          string
	method, url, contentType, tokenPath string
	headers                             map[string]string
	body                                []byte
}

func (r tokenRequest) send(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, identityIn)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, firstNonEmpty(r.method, http.MethodPost), r.url, bytes.NewReader(r.body))
	if err != nil {
		return "", withoutURL(err)
	}
	req.Header.Set("Content-Type", r.contentType)
	for name, value := range r.headers {
		if strings.TrimSpace(name) != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := identityClient.Do(req)
	if err != nil {
		return "", withoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if to, err := resp.Location(); err == nil && resp.StatusCode/100 == 3 {
		return "", r.redirected(resp.StatusCode, req.URL, to)
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, identityAnswer))
	if err != nil {
		return "", withoutURL(err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s failed (%d): %s", r.what, resp.StatusCode, printable(strings.TrimSpace(string(answer))))
	}
	return extractToken(answer, r.tokenPath)
}

// identityClient follows no redirect. With the status 307 or 308 the next server would get
// the password as well, whoever that is.
var identityClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// redirected returns the error for a service that sends a request on to another address. It
// says how to set that address.
func (r tokenRequest) redirected(status int, from, to *url.URL) error {
	address := withoutQuery(to)
	err := fmt.Errorf("%s failed (%d): the identity service redirects it to %s, and codeq follows no redirect", r.what, status, address)
	base := strings.TrimRight(r.base, "/")
	if route, ofBase := strings.CutPrefix(withoutQuery(from), base); ofBase && base != "" {
		if moved, same := strings.CutSuffix(address, route); same {
			return advise(err, "Set --iam-base-url or CODEQ_IAM_BASE_URL to %s.", moved)
		}
	}
	return advise(err, "If that is the right address, name it with %s.", r.flag)
}

// withoutQuery returns a URL without what can be a secret in it: the user, and the query,
// where a profile can have the API key.
func withoutQuery(u *url.URL) string {
	return printable(u.Scheme + "://" + u.Host + u.EscapedPath())
}

// withoutURL returns the error of a request with the server alone in the place of its URL,
// where a profile can have the API key.
func withoutURL(err error) error {
	var failed *url.Error
	if !errors.As(err, &failed) {
		return err
	}
	server := "the URL of the identity service"
	if u, invalid := url.Parse(failed.URL); invalid == nil {
		server = u.Scheme + "://" + u.Host
	}
	return fmt.Errorf("%s: %w", server, failed.Err)
}

// renderHeaders returns headers with what their values name in the place of it. A value
// stands in a header as it is: what a body of JSON escapes is not escaped here.
func renderHeaders(headers, vars map[string]string) (map[string]string, error) {
	rendered := make(map[string]string, len(headers))
	for name, value := range headers {
		if strings.TrimSpace(value) != "" {
			var err error
			if value, err = renderTemplate(value, vars); err != nil {
				return nil, fmt.Errorf("header %s: %w", name, err)
			}
		}
		rendered[name] = value
	}
	return rendered, nil
}

func renderTemplate(tpl string, vars map[string]string) (string, error) {
	if strings.TrimSpace(tpl) == "" {
		return "", errors.New("payload template is empty")
	}
	funcs := template.FuncMap{}
	for name, value := range vars {
		funcs[name] = func() string { return value }
	}
	t, err := template.New("tpl").Funcs(funcs).Option("missingkey=error").Parse(tpl)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, vars); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func extractToken(body []byte, path string) (string, error) {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return "", errors.New("invalid JSON response")
	}
	for name := range strings.SplitSeq(path, ".") {
		if name == "" {
			continue
		}
		fields, ok := value.(map[string]any)
		if !ok {
			return "", errors.New("token path not found")
		}
		if value, ok = fields[name]; !ok {
			return "", errors.New("token path not found")
		}
	}
	if token, ok := value.(string); ok && strings.TrimSpace(token) != "" {
		return token, nil
	}
	return "", errors.New("token not found at path")
}
