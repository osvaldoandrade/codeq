package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func (a *app) initCmd() *cobra.Command {
	var (
		p        profile // what the flags say
		noPrompt bool
	)
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Keep the address of a server and its tokens in a profile",
		Long: "Keeps the address of a server and its tokens in a profile, and asks for what no flag says. The commands after it\n" +
			"use that profile. With --profile it changes the one with that name, and what it is not told stays as it was.\n\n" +
			"The identity service is the one of codeq auth login. Leave it out when you have a token.",
		Example: "codeq init --base-url https://codeq.example.com --ca-cert ca.crt",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, path, err := loadConfig()
			if err != nil {
				return err
			}
			prof := cfg.Profiles[a.profile]
			a.fill(&p, prof)
			if !noPrompt {
				askForProfile(newDialog(cmd), &p)
			}
			prof.Auth = prof.Auth.moved(p.IAMBaseURL, prof.IAMBaseURL)
			prof.BaseURL, prof.IAMBaseURL, prof.IAMAPIKey = strings.TrimSpace(p.BaseURL), strings.TrimSpace(p.IAMBaseURL), strings.TrimSpace(p.IAMAPIKey)
			prof.ProducerToken = strings.TrimSpace(firstNonEmpty(p.ProducerToken, prof.ProducerToken))
			prof.WorkerToken = strings.TrimSpace(firstNonEmpty(p.WorkerToken, prof.WorkerToken))
			if cmd.Flags().Changed(flagAdmin) {
				prof.Admin = p.Admin
			}
			if err := a.tls.save(cmd, &prof.TLS); err != nil {
				return err
			}
			cfg.Profiles[a.profile], cfg.CurrentProfile = prof, a.profile
			if err := saveConfig(cfg, path); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s Initialized profile '%s' at %s\n", a.ok("[OK]"), a.profile, path)
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&p.BaseURL, "base-url", "", "URL of the server (default "+defaultBaseURL+")")
	flags.StringVar(&p.IAMBaseURL, "iam-base-url", "", "URL of the identity service, for codeq auth login")
	flags.StringVar(&p.IAMAPIKey, "iam-api-key", "", "API key for the identity service")
	flags.StringVar(&p.ProducerToken, "producer-token", "", "Token of a producer or an administrator")
	flags.StringVar(&p.WorkerToken, "worker-token", "", "Token of a worker, a JWT")
	flags.BoolVar(&p.Admin, flagAdmin, false, "Send X-Role: ADMIN with this profile")
	flags.BoolVar(&noPrompt, "no-prompt", false, "Ask nothing")
	return cmd
}

// fill completes what the flags say about the addresses with what the profile has.
func (a *app) fill(p *profile, saved profile) {
	p.BaseURL = firstNonEmpty(p.BaseURL, saved.BaseURL, defaultBaseURL)
	p.IAMBaseURL = firstNonEmpty(p.IAMBaseURL, saved.IAMBaseURL, a.iamBaseURL)
	p.IAMAPIKey = firstNonEmpty(p.IAMAPIKey, saved.IAMAPIKey, a.iamAPIKey)
}

// askForProfile has the user confirm the addresses, and asks for the tokens that no flag
// has named.
func askForProfile(d *dialog, p *profile) {
	p.BaseURL = d.text("Base URL", p.BaseURL)
	p.IAMBaseURL = d.text("IAM Base URL", p.IAMBaseURL)
	p.IAMAPIKey = d.ask("IAM API Key", maskToken(p.IAMAPIKey), p.IAMAPIKey)
	if p.ProducerToken == "" {
		p.ProducerToken = d.text("Producer token (optional)", "")
	}
	if p.WorkerToken == "" {
		p.WorkerToken = d.text("Worker token (optional)", "")
	}
}
