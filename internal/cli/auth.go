package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/template"

	"github.com/spf13/cobra"
)

const defaultIAMBaseURL = "https://api.storifly.ai/v1/accounts"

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

func authCmd(profileName *string, iamBaseURL *string, iamAPIKey *string, ui *ui) *cobra.Command {
	auth := &cobra.Command{
		Use:   "auth",
		Short: "Manage stored credentials",
	}

	var (
		producerToken string
		workerToken   string
		admin         bool
		clearAll      bool
	)

	set := &cobra.Command{
		Use:   "set",
		Short: "Store tokens in config",
		RunE: func(cmd *cobra.Command, args []string) error {
			if producerToken == "" && workerToken == "" && !cmd.Flags().Changed("admin") {
				return errors.New("provide --producer-token and/or --worker-token (or --admin)")
			}
			cfg, cfgPath, err := loadConfig()
			if err != nil {
				return err
			}
			active := resolveProfileName(*profileName, cfg)
			prof := cfg.Profiles[active]
			if producerToken != "" {
				prof.ProducerToken = strings.TrimSpace(producerToken)
			}
			if workerToken != "" {
				prof.WorkerToken = strings.TrimSpace(workerToken)
			}
			if producerToken != "" && workerToken == "" {
				prof.Token = strings.TrimSpace(producerToken)
			}
			if workerToken != "" && producerToken == "" {
				prof.Token = strings.TrimSpace(workerToken)
			}
			if cmd.Flags().Changed("admin") {
				prof.Admin = admin
			}
			if cfg.Profiles == nil {
				cfg.Profiles = map[string]profile{}
			}
			cfg.Profiles[active] = prof
			if cfg.CurrentProfile == "" || *profileName != "" {
				cfg.CurrentProfile = active
			}
			if err := saveConfig(cfg, cfgPath); err != nil {
				return err
			}
			fmt.Printf("%s Credentials updated for '%s'\n", ui.ok("[OK]"), active)
			return nil
		},
	}
	set.Flags().StringVar(&producerToken, "producer-token", "", "Producer token")
	set.Flags().StringVar(&workerToken, "worker-token", "", "Worker token (JWT)")
	set.Flags().BoolVar(&admin, "admin", false, "Set admin for profile")

	var (
		loginEmail        string
		loginPassword     string
		loginURL          string
		loginMethod       string
		loginCT           string
		loginPayload      string
		loginPayloadFile  string
		loginTokenPath    string
		saveLoginConfig   bool
		headerKVs         []string
		exchangeURL       string
		exchangeMethod    string
		exchangeCT        string
		exchangeTokenPath string
		exchangeAudience  string
		exchangeTenantID  string
		exchangeScopes    []string
		exchangeHeaderKVs []string
		noExchange        bool
		noPrompt          bool
	)
	login := &cobra.Command{
		Use:   "login",
		Short: "Login via IAM, exchange idToken for accessToken, and store it",
		RunE: func(cmd *cobra.Command, args []string) error {
			email := strings.TrimSpace(loginEmail)
			password := strings.TrimSpace(loginPassword)
			if email == "" && !noPrompt {
				reader := bufio.NewReader(os.Stdin)
				email = prompt(reader, "Email", "")
			}
			if password == "" && !noPrompt {
				p, err := promptSecret("Password")
				if err != nil {
					return err
				}
				password = p
			}
			if email == "" || password == "" {
				return errors.New("email and password are required")
			}

			cfg, cfgPath, err := loadConfig()
			if err != nil {
				return err
			}
			active := resolveProfileName(*profileName, cfg)
			if *profileName == "" {
				active = profileFromEmail(email)
			}
			prof := cfg.Profiles[active]
			if prof.IAMBaseURL == "" {
				prof.IAMBaseURL = *iamBaseURL
			}
			if prof.IAMAPIKey == "" {
				prof.IAMAPIKey = *iamAPIKey
			}

			loginCfg := prof.Auth.Login
			if loginCfg.URLTemplate == "" {
				loginCfg = defaultLoginConfig(prof.IAMBaseURL)
			}
			if strings.TrimSpace(loginURL) != "" {
				loginCfg.URLTemplate = loginURL
			}
			if strings.TrimSpace(loginMethod) != "" {
				loginCfg.Method = loginMethod
			}
			if strings.TrimSpace(loginCT) != "" {
				loginCfg.ContentType = loginCT
			}
			if strings.TrimSpace(loginTokenPath) != "" {
				loginCfg.TokenPath = loginTokenPath
			}
			if strings.TrimSpace(loginPayload) != "" {
				loginCfg.BodyTemplate = loginPayload
			}
			if strings.TrimSpace(loginPayloadFile) != "" {
				// #nosec G304 -- the operator explicitly selects this same-user CLI input file.
				data, err := os.ReadFile(loginPayloadFile)
				if err != nil {
					return err
				}
				loginCfg.BodyTemplate = string(data)
			}
			if len(headerKVs) > 0 {
				if loginCfg.Headers == nil {
					loginCfg.Headers = map[string]string{}
				}
				for _, kv := range headerKVs {
					k, v, ok := strings.Cut(kv, ":")
					if !ok {
						return fmt.Errorf("invalid header: %s (expected Key: Value)", kv)
					}
					loginCfg.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}

			exchangeCfg := prof.Auth.Exchange
			if exchangeCfg.URLTemplate == "" {
				exchangeCfg = defaultExchangeConfig(prof.IAMBaseURL)
			}
			if strings.TrimSpace(exchangeURL) != "" {
				exchangeCfg.URLTemplate = exchangeURL
			}
			if strings.TrimSpace(exchangeMethod) != "" {
				exchangeCfg.Method = exchangeMethod
			}
			if strings.TrimSpace(exchangeCT) != "" {
				exchangeCfg.ContentType = exchangeCT
			}
			if strings.TrimSpace(exchangeTokenPath) != "" {
				exchangeCfg.TokenPath = exchangeTokenPath
			}
			if strings.TrimSpace(exchangeAudience) != "" {
				exchangeCfg.Audience = exchangeAudience
			}
			if strings.TrimSpace(exchangeTenantID) != "" {
				exchangeCfg.TenantID = exchangeTenantID
			}
			if len(exchangeScopes) > 0 {
				exchangeCfg.Scopes = exchangeScopes
			}
			if len(exchangeHeaderKVs) > 0 {
				if exchangeCfg.Headers == nil {
					exchangeCfg.Headers = map[string]string{}
				}
				for _, kv := range exchangeHeaderKVs {
					k, v, ok := strings.Cut(kv, ":")
					if !ok {
						return fmt.Errorf("invalid exchange header: %s (expected Key: Value)", kv)
					}
					exchangeCfg.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}

			idToken, err := iamLoginGeneric(loginCfg, prof.IAMBaseURL, prof.IAMAPIKey, email, password)
			if err != nil {
				return err
			}
			token := idToken
			if !noExchange {
				accessToken, err := iamExchange(exchangeCfg, prof.IAMBaseURL, prof.IAMAPIKey, idToken)
				if err != nil {
					return err
				}
				token = accessToken
			}

			prof.Token = token
			prof.ProducerToken = token

			if cfg.Profiles == nil {
				cfg.Profiles = map[string]profile{}
			}
			if saveLoginConfig {
				prof.Auth.Login = loginCfg
				prof.Auth.Exchange = exchangeCfg
			}
			cfg.Profiles[active] = prof
			cfg.CurrentProfile = active
			if err := saveConfig(cfg, cfgPath); err != nil {
				return err
			}
			fmt.Printf("%s Logged in. Token stored for '%s'\n", ui.ok("[OK]"), active)
			return nil
		},
	}
	login.Flags().StringVar(&loginEmail, "email", "", "Email for login")
	login.Flags().StringVar(&loginPassword, "password", "", "Password for login")
	login.Flags().StringVar(&loginURL, "login-url", "", "Override IAM login URL (template allowed)")
	login.Flags().StringVar(&loginMethod, "method", "", "HTTP method (default POST)")
	login.Flags().StringVar(&loginCT, "content-type", "", "Content-Type override")
	login.Flags().StringVar(&loginPayload, "payload", "", "Login payload (template allowed)")
	login.Flags().StringVar(&loginPayloadFile, "payload-file", "", "Login payload file (template allowed)")
	login.Flags().StringVar(&loginTokenPath, "token-path", "", "JSON token path (default idToken)")
	login.Flags().StringArrayVar(&headerKVs, "header", nil, "Extra headers (Key: Value)")
	login.Flags().StringVar(&exchangeURL, "exchange-url", "", "Override IAM token exchange URL (template allowed)")
	login.Flags().StringVar(&exchangeMethod, "exchange-method", "", "Token exchange HTTP method (default POST)")
	login.Flags().StringVar(&exchangeCT, "exchange-content-type", "", "Token exchange Content-Type override")
	login.Flags().StringVar(&exchangeTokenPath, "exchange-token-path", "", "Token exchange JSON token path (default accessToken)")
	login.Flags().StringVar(&exchangeAudience, "audience", "", "Access token audience for exchange")
	login.Flags().StringVar(&exchangeTenantID, "tenant-id", "", "Tenant ID for exchange (optional)")
	login.Flags().StringArrayVar(&exchangeScopes, "scope", nil, "Requested scopes for exchange (repeatable)")
	login.Flags().StringArrayVar(&exchangeHeaderKVs, "exchange-header", nil, "Extra token exchange headers (Key: Value)")
	login.Flags().BoolVar(&noExchange, "no-exchange", false, "Skip token exchange and store idToken (dev only)")
	login.Flags().BoolVar(&saveLoginConfig, "save", true, "Save login/exchange config for this profile")
	login.Flags().BoolVar(&noPrompt, "no-prompt", false, "Disable interactive prompts")

	show := &cobra.Command{
		Use:   "show",
		Short: "Show stored credentials (masked)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, _, err := loadConfig()
			if err != nil {
				return err
			}
			active := resolveProfileName(*profileName, cfg)
			prof := cfg.Profiles[active]
			loginCfg := prof.Auth.Login
			if loginCfg.URLTemplate == "" {
				loginCfg = defaultLoginConfig(prof.IAMBaseURL)
			}
			exchangeCfg := prof.Auth.Exchange
			if exchangeCfg.URLTemplate == "" {
				exchangeCfg = defaultExchangeConfig(prof.IAMBaseURL)
			}

			fmt.Printf("%s Profile: %s\n", ui.title("codeq"), active)
			fmt.Printf("%s Base URL: %s\n", ui.info("•"), emptyOr(prof.BaseURL, "<unset>"))
			fmt.Printf("%s CA cert:  %s\n", ui.info("•"), emptyOr(prof.TLS.CACert, "<unset>"))
			fmt.Printf("%s Client cert: %s\n", ui.info("•"), emptyOr(prof.TLS.ClientCert, "<unset>"))
			fmt.Printf("%s Insecure: %v\n", ui.info("•"), prof.TLS.Insecure)
			fmt.Printf("%s IAM URL:  %s\n", ui.info("•"), emptyOr(prof.IAMBaseURL, "<unset>"))
			fmt.Printf("%s API Key:  %s\n", ui.info("•"), maskToken(prof.IAMAPIKey))
			fmt.Printf("%s Login URL: %s\n", ui.info("•"), emptyOr(loginCfg.URLTemplate, "<unset>"))
			fmt.Printf("%s Token Path: %s\n", ui.info("•"), emptyOr(loginCfg.TokenPath, "<unset>"))
			fmt.Printf("%s Exchange URL: %s\n", ui.info("•"), emptyOr(exchangeCfg.URLTemplate, "<unset>"))
			fmt.Printf("%s Exchange Token Path: %s\n", ui.info("•"), emptyOr(exchangeCfg.TokenPath, "<unset>"))
			fmt.Printf("%s Audience: %s\n", ui.info("•"), emptyOr(exchangeCfg.Audience, "<unset>"))
			fmt.Printf("%s Token:    %s\n", ui.info("•"), maskToken(firstNonEmpty(prof.Token, prof.ProducerToken, prof.WorkerToken)))
			fmt.Printf("%s Admin:    %v\n", ui.info("•"), prof.Admin)
			return nil
		},
	}

	clear := &cobra.Command{
		Use:   "clear",
		Short: "Clear stored tokens",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cfgPath, err := loadConfig()
			if err != nil {
				return err
			}
			active := resolveProfileName(*profileName, cfg)
			prof := cfg.Profiles[active]

			if clearAll || (!cmd.Flags().Changed("producer") && !cmd.Flags().Changed("worker")) {
				prof.ProducerToken = ""
				prof.WorkerToken = ""
				prof.Token = ""
			} else {
				if cmd.Flags().Changed("producer") {
					prof.ProducerToken = ""
					prof.Token = ""
				}
				if cmd.Flags().Changed("worker") {
					prof.WorkerToken = ""
					prof.Token = ""
				}
			}
			cfg.Profiles[active] = prof
			if err := saveConfig(cfg, cfgPath); err != nil {
				return err
			}
			fmt.Printf("%s Tokens cleared for '%s'\n", ui.ok("[OK]"), active)
			return nil
		},
	}
	clear.Flags().Bool("producer", false, "Clear producer token")
	clear.Flags().Bool("worker", false, "Clear worker token")
	clear.Flags().BoolVar(&clearAll, "all", false, "Clear all tokens")

	auth.AddCommand(login, set, show, clear)
	return auth
}

func defaultLoginConfig(iamBaseURL string) loginConfig {
	base := strings.TrimRight(iamBaseURL, "/")
	if base == "" {
		base = defaultIAMBaseURL
	}
	return loginConfig{
		URLTemplate:  base + "/signInWithPassword?key={{apiKey}}",
		Method:       "POST",
		ContentType:  "application/json",
		TokenPath:    "idToken",
		BodyTemplate: `{"email":"{{email}}","password":"{{password}}"}`,
		Headers:      map[string]string{},
	}
}

func defaultExchangeConfig(iamBaseURL string) exchangeConfig {
	base := strings.TrimRight(iamBaseURL, "/")
	if base == "" {
		base = defaultIAMBaseURL
	}
	return exchangeConfig{
		URLTemplate: base + "/token/exchange?key={{apiKey}}",
		Method:      "POST",
		ContentType: "application/json",
		TokenPath:   "accessToken",
		Audience:    "codeq-producer",
		Headers:     map[string]string{},
	}
}

func iamLoginGeneric(cfg loginConfig, iamBaseURL, apiKey, email, password string) (string, error) {
	if strings.TrimSpace(cfg.URLTemplate) == "" {
		cfg = defaultLoginConfig(iamBaseURL)
	}
	if cfg.Method == "" {
		cfg.Method = "POST"
	}
	if cfg.ContentType == "" {
		cfg.ContentType = "application/json"
	}
	if cfg.TokenPath == "" {
		cfg.TokenPath = "idToken"
	}

	vars := map[string]string{
		"email":      email,
		"password":   password,
		"apiKey":     apiKey,
		"iamBaseUrl": strings.TrimRight(iamBaseURL, "/"),
	}
	loginURL, err := renderTemplate(cfg.URLTemplate, vars)
	if err != nil {
		return "", err
	}
	bodyStr, err := renderTemplate(cfg.BodyTemplate, vars)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest(cfg.Method, loginURL, bytes.NewReader([]byte(bodyStr)))
	if err != nil {
		return "", withoutURL(err)
	}
	req.Header.Set("Content-Type", cfg.ContentType)
	for k, v := range cfg.Headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", withoutURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		out, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("login failed (%d): %s", resp.StatusCode, string(out))
	}
	raw, _ := io.ReadAll(resp.Body)
	token, err := extractToken(raw, cfg.TokenPath)
	if err != nil {
		return "", err
	}
	return token, nil
}

func iamExchange(cfg exchangeConfig, iamBaseURL, apiKey, idToken string) (string, error) {
	if strings.TrimSpace(cfg.URLTemplate) == "" {
		cfg = defaultExchangeConfig(iamBaseURL)
	}
	if cfg.Method == "" {
		cfg.Method = "POST"
	}
	if cfg.ContentType == "" {
		cfg.ContentType = "application/json"
	}
	if cfg.TokenPath == "" {
		cfg.TokenPath = "accessToken"
	}

	vars := map[string]string{
		"apiKey":     apiKey,
		"iamBaseUrl": strings.TrimRight(iamBaseURL, "/"),
	}
	exchangeURL, err := renderTemplate(cfg.URLTemplate, vars)
	if err != nil {
		return "", err
	}

	body := map[string]any{
		"idToken": idToken,
	}
	if strings.TrimSpace(cfg.Audience) != "" {
		body["audience"] = strings.TrimSpace(cfg.Audience)
	}
	if strings.TrimSpace(cfg.TenantID) != "" {
		body["tenantId"] = strings.TrimSpace(cfg.TenantID)
	}
	if len(cfg.Scopes) > 0 {
		var scopes []string
		for _, s := range cfg.Scopes {
			if v := strings.TrimSpace(s); v != "" {
				scopes = append(scopes, v)
			}
		}
		if len(scopes) > 0 {
			body["scopes"] = scopes
		}
	}
	b, _ := json.Marshal(body)

	req, err := http.NewRequest(cfg.Method, exchangeURL, bytes.NewReader(b))
	if err != nil {
		return "", withoutURL(err)
	}
	req.Header.Set("Content-Type", cfg.ContentType)
	for k, v := range cfg.Headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", withoutURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		out, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("token exchange failed (%d): %s", resp.StatusCode, string(out))
	}
	raw, _ := io.ReadAll(resp.Body)
	token, err := extractToken(raw, cfg.TokenPath)
	if err != nil {
		return "", err
	}
	return token, nil
}

// withoutURL returns an error of net/http with the server alone in the place of its URL,
// because the API key is a part of that.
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

func renderTemplate(tpl string, vars map[string]string) (string, error) {
	if strings.TrimSpace(tpl) == "" {
		return "", errors.New("payload template is empty")
	}
	funcs := template.FuncMap{}
	for k, v := range vars {
		val := v
		funcs[k] = func() string { return val }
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
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return "", errors.New("invalid JSON response")
	}
	curr := v
	for _, p := range strings.Split(path, ".") {
		if p == "" {
			continue
		}
		m, ok := curr.(map[string]any)
		if !ok {
			return "", errors.New("token path not found")
		}
		curr, ok = m[p]
		if !ok {
			return "", errors.New("token path not found")
		}
	}
	if s, ok := curr.(string); ok && strings.TrimSpace(s) != "" {
		return s, nil
	}
	return "", errors.New("token not found at path")
}
