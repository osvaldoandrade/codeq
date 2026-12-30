package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

func (a *app) authCmd() *cobra.Command {
	return group(&cobra.Command{
		Use:   "auth",
		Short: "Tokens of the profile, and what they are good for",
	}, a.loginCmd(), a.authSetCmd(), a.authShowCmd(), a.authClearCmd(), a.whoAmICmd())
}

func (a *app) authSetCmd() *cobra.Command {
	var (
		producer, worker string
		admin            bool
	)
	cmd := &cobra.Command{
		Use:     "set",
		Short:   "Keep a token in the profile",
		Example: "codeq auth set --producer-token \"$TOKEN\"",
		RunE: func(cmd *cobra.Command, _ []string) error {
			producer, worker := strings.TrimSpace(producer), strings.TrimSpace(worker)
			if producer == "" && worker == "" && !cmd.Flags().Changed(flagAdmin) {
				return errors.New("provide --producer-token and/or --worker-token (or --admin)")
			}
			return a.changeProfile(cmd, "Credentials updated for '%s'", func(cfg *cliConfig, p *profile) {
				cfg.CurrentProfile = a.profile
				p.ProducerToken = firstNonEmpty(producer, p.ProducerToken)
				p.WorkerToken = firstNonEmpty(worker, p.WorkerToken)
				if producer == "" || worker == "" { // a single one is for both roles
					p.Token = firstNonEmpty(producer, worker, p.Token)
				}
				if cmd.Flags().Changed(flagAdmin) {
					p.Admin = admin
				}
			})
		},
	}
	cmd.Flags().StringVar(&producer, "producer-token", "", "Token of a producer or an administrator")
	cmd.Flags().StringVar(&worker, "worker-token", "", "Token of a worker, a JWT")
	cmd.Flags().BoolVar(&admin, flagAdmin, false, "Send X-Role: ADMIN with this profile")
	return cmd
}

func (a *app) authClearCmd() *cobra.Command {
	var producer, worker, all bool
	cmd := &cobra.Command{
		Use:     "clear",
		Short:   "Remove the tokens from the profile",
		Example: "codeq auth clear --worker",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if all || !producer && !worker {
				producer, worker = true, true
			}
			return a.changeProfile(cmd, "Tokens cleared for '%s'", func(_ *cliConfig, p *profile) {
				p.Token = ""
				if producer {
					p.ProducerToken = ""
				}
				if worker {
					p.WorkerToken = ""
				}
			})
		},
	}
	cmd.Flags().BoolVar(&producer, "producer", false, "Only the token of the producer")
	cmd.Flags().BoolVar(&worker, nameWorker, false, "Only the token of the worker")
	cmd.Flags().BoolVar(&all, "all", false, "Both, which is the default")
	return cmd
}

// changeProfile changes the active profile, and says so with its name.
func (a *app) changeProfile(cmd *cobra.Command, said string, change func(cfg *cliConfig, p *profile)) error {
	cfg, path, err := loadConfig()
	if err != nil {
		return err
	}
	prof := cfg.Profiles[a.profile]
	change(&cfg, &prof)
	cfg.Profiles[a.profile] = prof
	if err := saveConfig(cfg, path); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s "+said+"\n", a.ok("[OK]"), a.profile)
	return err
}

func (a *app) whoAmICmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "whoami",
		Short:   "Show what the server reads in the token: tenant, scopes and end",
		Example: "codeq auth whoami",
		Args:    cobra.NoArgs,
		RunE: a.online(func(c *conn, _ []string) error {
			if _, err := c.api.WhoAmI(c.within(answerIn)); err != nil {
				return err
			}
			return c.printFields(nil)
		}),
	}
	cmd.Flags().BoolVar(&a.asWorker, nameWorker, false, "Ask about the token that codeq worker start uses")
	return prints(cmd, formatTable)
}

// shownProfile is a profile without its secrets.
type shownProfile struct {
	Profile           string `json:"profile"`
	BaseURL           string `json:"baseUrl"`
	CACert            string `json:"caCert"`
	ClientCert        string `json:"clientCert"`
	Insecure          bool   `json:"insecure"`
	IAMBaseURL        string `json:"iamBaseUrl"`
	IAMAPIKey         string `json:"iamApiKey"`
	LoginURL          string `json:"loginUrl"`
	LoginHeaders      string `json:"loginHeaders"`
	TokenPath         string `json:"tokenPath"`
	ExchangeURL       string `json:"exchangeUrl"`
	ExchangeHeaders   string `json:"exchangeHeaders"`
	ExchangeTokenPath string `json:"exchangeTokenPath"`
	Audience          string `json:"audience"`
	ProducerToken     string `json:"producerToken"`
	WorkerToken       string `json:"workerToken"`
	Admin             bool   `json:"admin"`

	token string
}

// givenParameter matches a parameter of a URL that somebody has put a value in, where the
// template has {{apiKey}}.
var givenParameter = regexp.MustCompile(`([?&][^=&#]+=)[^&#{][^&#]*`)

// namesAlone matches the value of a header that has nothing of its own in it, only names of
// what stands in their place, as {{apiKey}}.
var namesAlone = regexp.MustCompile(`^(\{\{\s*[A-Za-z]+\s*\}\})+$`)

// shownHeaders returns the headers of a request in the order of their names. A value that
// somebody has put in, where the template has {{apiKey}}, is not shown.
func shownHeaders(headers map[string]string) string {
	shown := make([]string, 0, len(headers))
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		value := headers[name]
		if !namesAlone.MatchString(value) {
			value = hidden
		}
		shown = append(shown, name+": "+value)
	}
	return strings.Join(shown, ", ")
}

// partOf returns what is shown of the first secret that there is, and nothing for none.
func partOf(secrets ...string) string {
	secret := firstNonEmpty(secrets...)
	if secret == "" {
		return ""
	}
	return maskToken(secret)
}

func (p *profile) shown(name string) shownProfile {
	auth := p.Auth.withDefaults(p.IAMBaseURL)
	return shownProfile{
		Profile: name, BaseURL: p.BaseURL,
		CACert: p.TLS.CACert, ClientCert: p.TLS.ClientCert, Insecure: p.TLS.Insecure,
		IAMBaseURL: p.IAMBaseURL, IAMAPIKey: partOf(p.IAMAPIKey),
		LoginURL: givenParameter.ReplaceAllString(auth.Login.URLTemplate, "$1"+hidden), TokenPath: auth.Login.TokenPath,
		LoginHeaders: shownHeaders(auth.Login.Headers),
		ExchangeURL:  givenParameter.ReplaceAllString(auth.Exchange.URLTemplate, "$1"+hidden), ExchangeTokenPath: auth.Exchange.TokenPath,
		ExchangeHeaders: shownHeaders(auth.Exchange.Headers),
		Audience:        auth.Exchange.Audience,
		ProducerToken:   partOf(p.ProducerToken, p.Token), WorkerToken: partOf(p.WorkerToken, p.Token),
		Admin: p.Admin,
		token: partOf(p.Token, p.ProducerToken, p.WorkerToken),
	}
}

func (a *app) authShowCmd() *cobra.Command {
	return printsOwn(&cobra.Command{
		Use:     "show",
		Short:   "Show the profile, with a part of each secret only",
		Example: "codeq auth show",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _, err := loadConfig()
			if err != nil {
				return err
			}
			prof := cfg.Profiles[a.profile]
			shown := prof.shown(a.profile)
			if f := formatOf(cmd); f != "" {
				return f.printOwn(cmd.OutOrStdout(), shown)
			}
			return a.printProfile(cmd.OutOrStdout(), &shown)
		},
	}, "a line for each setting")
}

func (a *app) printProfile(out io.Writer, p *shownProfile) error {
	var text strings.Builder
	fmt.Fprintf(&text, "%s Profile: %s\n", a.title(program), p.Profile)
	for _, line := range []struct {
		name  string
		value any
	}{
		{"Base URL: ", p.BaseURL},
		{"CA cert:  ", p.CACert},
		{"Client cert: ", p.ClientCert},
		{"Insecure: ", p.Insecure},
		{"IAM URL:  ", p.IAMBaseURL},
		{"API Key:  ", p.IAMAPIKey},
		{"Login URL: ", p.LoginURL},
		{"Login Headers: ", p.LoginHeaders},
		{"Token Path: ", p.TokenPath},
		{"Exchange URL: ", p.ExchangeURL},
		{"Exchange Headers: ", p.ExchangeHeaders},
		{"Exchange Token Path: ", p.ExchangeTokenPath},
		{"Audience: ", p.Audience},
		{"Token:    ", p.token},
		{"Admin:    ", p.Admin},
	} {
		fmt.Fprintf(&text, "%s %s%s\n", a.info("•"), line.name, emptyOr(fmt.Sprint(line.value), unset))
	}
	_, err := io.WriteString(out, text.String())
	return err
}
