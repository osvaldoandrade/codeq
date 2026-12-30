package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// login has the flags of codeq auth login. first and second are what they say about the two
// requests to the identity service, and an empty field says nothing.
type login struct {
	email, password        string
	first                  loginConfig
	second                 exchangeConfig
	bodyFile               string
	headers, secondHeaders []string
	noExchange, keep       bool
	noPrompt               bool
}

func (a *app) loginCmd() *cobra.Command {
	l := &login{}
	cmd := &cobra.Command{
		Use:   nameLogin,
		Short: "Get a token from an identity service and keep it in the profile",
		Long: "Logs in at an identity service with an email address and a password, exchanges the token that it returns\n" +
			"for one of codeQ, and keeps that in the profile. Asks for what is missing.\n\n" +
			"The address of the service comes from --iam-base-url, CODEQ_IAM_BASE_URL or the profile. The login goes to its\n" +
			"route signInWithPassword and the exchange to token/exchange, with the API key of the service in the header\n" +
			keyHeader + " and with no query.\n\n" +
			"The other flags are for a service with other routes. The URL, the value of a header and the body of the login\n" +
			"can have {{email}}, {{password}}, {{apiKey}} and {{iamBaseUrl}} in them, and the URL and the value of a header\n" +
			"of the exchange {{apiKey}} and {{iamBaseUrl}}. A request with a URL of its own has the API key where one of\n" +
			"these names it, and nowhere else.\n\n" +
			"codeq auth set keeps a token that you have from somewhere else.",
		Example: "codeq auth login --iam-base-url https://id.example.com/v1/accounts --email you@example.com",
		RunE:    func(cmd *cobra.Command, _ []string) error { return a.login(cmd, l) },
	}
	flags := cmd.Flags()
	flags.StringVar(&l.email, "email", "", "Email address")
	flags.StringVar(&l.password, "password", "", "Password. Better let the command ask: others can see a command line")
	flags.StringVar(&l.first.URLTemplate, "login-url", "", "URL of the login")
	flags.StringVar(&l.first.Method, "method", "", "HTTP method of the login (default POST)")
	flags.StringVar(&l.first.ContentType, "content-type", "", "Content-Type of the login (default "+contentJSON+")")
	flags.StringVar(&l.first.BodyTemplate, "payload", "", "Body of the login")
	flags.StringVar(&l.bodyFile, "payload-file", "", "File with the body of the login")
	flags.StringVar(&l.first.TokenPath, "token-path", "", "Where the token is in the JSON of the answer, with dots (default idToken)")
	flags.StringArrayVar(&l.headers, "header", nil, "Header of the login, as Key: Value (repeatable)")
	flags.StringVar(&l.second.URLTemplate, "exchange-url", "", "URL of the exchange")
	flags.StringVar(&l.second.Method, "exchange-method", "", "HTTP method of the exchange (default POST)")
	flags.StringVar(&l.second.ContentType, "exchange-content-type", "", "Content-Type of the exchange (default "+contentJSON+")")
	flags.StringVar(&l.second.TokenPath, "exchange-token-path", "", "Where the token is in the answer to the exchange (default accessToken)")
	flags.StringVar(&l.second.Audience, "audience", "", "Audience of the token (default "+defaultIdentityAudience+")")
	flags.StringVar(&l.second.TenantID, "tenant-id", "", "Tenant of the token")
	flags.StringArrayVar(&l.second.Scopes, "scope", nil, "Scope of the token (repeatable)")
	flags.StringArrayVar(&l.secondHeaders, "exchange-header", nil, "Header of the exchange, as Key: Value (repeatable)")
	flags.BoolVar(&l.noExchange, "no-exchange", false, "Keep the token of the login itself")
	flags.BoolVar(&l.keep, "save", true, "Keep these settings in the profile, for the next login")
	flags.BoolVar(&l.noPrompt, "no-prompt", false, "Ask nothing, and fail when something is missing")
	return cmd
}

func (a *app) login(cmd *cobra.Command, l *login) error {
	cfg, path, err := loadConfig()
	if err != nil {
		return err
	}
	prof := cfg.Profiles[a.profile]
	if err := a.complete(l, prof.Auth, newDialog(cmd)); err != nil {
		return err
	}
	settings, err := l.apply(prof.Auth.moved(a.iamBaseURL, prof.IAMBaseURL), a.iamBaseURL)
	if err != nil {
		return err
	}
	token, err := l.token(cmd.Context(), identity{base: a.iamBaseURL, apiKey: a.iamAPIKey}, settings)
	if err != nil {
		return err
	}
	prof.Token, prof.ProducerToken = token, token
	if l.keep {
		prof.Auth, prof.IAMBaseURL, prof.IAMAPIKey = settings, "", ""
	}
	prof.IAMBaseURL = firstNonEmpty(prof.IAMBaseURL, a.iamBaseURL)
	prof.IAMAPIKey = firstNonEmpty(prof.IAMAPIKey, a.iamAPIKey)
	cfg.Profiles[a.profile], cfg.CurrentProfile = prof, a.profile
	if err := saveConfig(cfg, path); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s Logged in. Token stored for '%s'\n", a.ok("[OK]"), a.profile)
	return err
}

// complete asks for what neither the flags nor the profile say, and fails when something is
// missing after that.
func (a *app) complete(l *login, saved authConfig, asks *dialog) error {
	needsAddress := a.iamBaseURL == "" && l.needsAddress(saved)
	if needsAddress && !l.noPrompt {
		a.iamBaseURL = asks.text("IAM Base URL", "")
	}
	if needsAddress && a.iamBaseURL == "" {
		return advise(errors.New("the address of the identity service is not set"),
			"Name it with --iam-base-url or CODEQ_IAM_BASE_URL, or keep it in the profile with codeq init.")
	}
	l.email, l.password = strings.TrimSpace(l.email), strings.TrimSpace(l.password)
	if !l.noPrompt {
		if err := l.askWho(asks); err != nil {
			return err
		}
	}
	if l.email == "" || l.password == "" {
		return errors.New("email and password are required")
	}
	return nil
}

// askWho asks for the email and the password that the flags do not have.
func (l *login) askWho(asks *dialog) error {
	if l.email == "" {
		l.email = asks.text("Email", "")
	}
	if l.password != "" {
		return nil
	}
	var err error
	l.password, err = asks.password("Password")
	return err
}

// needsAddress reports whether a request has no URL of its own.
func (l *login) needsAddress(saved authConfig) bool {
	return firstNonEmpty(l.first.URLTemplate, saved.Login.URLTemplate) == "" ||
		!l.noExchange && firstNonEmpty(l.second.URLTemplate, saved.Exchange.URLTemplate) == ""
}

// apply returns the settings of a profile with the usual routes at base for a request that
// has no URL, and with what the flags say.
func (l *login) apply(saved authConfig, base string) (authConfig, error) {
	settings := saved.withDefaults(base)
	// The header with the API key is a part of the usual route. A URL of a flag is another
	// route, which gets the key where the flags name it.
	if saved.Login.URLTemplate == "" && l.first.URLTemplate != "" {
		settings.Login.Headers = saved.Login.Headers
	}
	if saved.Exchange.URLTemplate == "" && l.second.URLTemplate != "" {
		settings.Exchange.Headers = saved.Exchange.Headers
	}
	if l.bodyFile != "" {
		body, err := os.ReadFile(filepath.Clean(l.bodyFile))
		if err != nil {
			return settings, err
		}
		l.first.BodyTemplate = string(body)
	}
	for _, field := range []struct {
		said    string
		setting *string
	}{
		{l.first.URLTemplate, &settings.Login.URLTemplate},
		{l.first.Method, &settings.Login.Method},
		{l.first.ContentType, &settings.Login.ContentType},
		{l.first.TokenPath, &settings.Login.TokenPath},
		{l.first.BodyTemplate, &settings.Login.BodyTemplate},
		{l.second.URLTemplate, &settings.Exchange.URLTemplate},
		{l.second.Method, &settings.Exchange.Method},
		{l.second.ContentType, &settings.Exchange.ContentType},
		{l.second.TokenPath, &settings.Exchange.TokenPath},
		{l.second.Audience, &settings.Exchange.Audience},
		{l.second.TenantID, &settings.Exchange.TenantID},
	} {
		*field.setting = firstNonEmpty(field.said, *field.setting)
	}
	if len(l.second.Scopes) > 0 {
		settings.Exchange.Scopes = l.second.Scopes
	}
	var err error
	if settings.Login.Headers, err = withHeaders(settings.Login.Headers, "--header", l.headers); err != nil {
		return settings, err
	}
	settings.Exchange.Headers, err = withHeaders(settings.Exchange.Headers, "--exchange-header", l.secondHeaders)
	return settings, err
}

// withHeaders returns headers with the ones of a flag.
func withHeaders(headers map[string]string, flag string, said []string) (map[string]string, error) {
	all := map[string]string{}
	maps.Copy(all, headers)
	for _, header := range said {
		name, value, ok := strings.Cut(header, ":")
		if !ok { // the header can have a secret in it
			return nil, fmt.Errorf("%s takes a header as Key: Value", flag)
		}
		all[strings.TrimSpace(name)] = strings.TrimSpace(value)
	}
	return all, nil
}

func (l *login) token(ctx context.Context, service identity, settings authConfig) (string, error) {
	token, err := service.login(ctx, settings.Login, l.email, l.password)
	if err != nil || l.noExchange {
		return token, err
	}
	return service.exchange(ctx, settings.Exchange, token)
}
