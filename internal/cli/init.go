package cli

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

func initCmd(profileName *string, iamBaseURL *string, iamAPIKey *string, security *tlsSettings, ui *ui) *cobra.Command {
	var (
		baseURL       string
		iamURL        string
		iamKey        string
		producerToken string
		workerToken   string
		admin         bool
		noPrompt      bool
	)
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize CLI config",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cfgPath, err := loadConfig()
			if err != nil {
				return err
			}
			active := resolveProfileName(*profileName, cfg)
			prof := cfg.Profiles[active]

			if baseURL == "" {
				baseURL = prof.BaseURL
			}
			if baseURL == "" {
				baseURL = "http://localhost:8080"
			}
			if iamURL == "" {
				iamURL = prof.IAMBaseURL
			}
			if iamURL == "" {
				iamURL = *iamBaseURL
			}
			if iamURL == "" {
				iamURL = defaultIAMBaseURL
			}
			if iamKey == "" {
				iamKey = prof.IAMAPIKey
			}
			if iamKey == "" {
				iamKey = *iamAPIKey
			}

			if !noPrompt {
				reader := bufio.NewReader(os.Stdin)
				baseURL = prompt(reader, "Base URL", baseURL)
				iamURL = prompt(reader, "IAM Base URL", iamURL)
				iamKey = prompt(reader, "IAM API Key", iamKey)
				if producerToken == "" {
					producerToken = prompt(reader, "Producer token (optional)", "")
				}
				if workerToken == "" {
					workerToken = prompt(reader, "Worker token (optional)", "")
				}
			}

			prof.BaseURL = strings.TrimSpace(baseURL)
			prof.IAMBaseURL = strings.TrimSpace(iamURL)
			prof.IAMAPIKey = strings.TrimSpace(iamKey)
			if prof.Auth.Login.URLTemplate == "" {
				prof.Auth.Login = defaultLoginConfig(prof.IAMBaseURL)
			}
			if prof.Auth.Exchange.URLTemplate == "" {
				prof.Auth.Exchange = defaultExchangeConfig(prof.IAMBaseURL)
			}
			if producerToken != "" {
				prof.ProducerToken = strings.TrimSpace(producerToken)
			}
			if workerToken != "" {
				prof.WorkerToken = strings.TrimSpace(workerToken)
			}
			if cmd.Flags().Changed("admin") {
				prof.Admin = admin
			}
			if err := security.save(cmd, &prof.TLS); err != nil {
				return err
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
			fmt.Printf("%s Initialized profile '%s' at %s\n", ui.ok("[OK]"), active, cfgPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&baseURL, "base-url", "", "Base URL for codeQ")
	cmd.Flags().StringVar(&iamURL, "iam-base-url", "", "IAM base URL")
	cmd.Flags().StringVar(&iamKey, "iam-api-key", "", "IAM API key")
	cmd.Flags().StringVar(&producerToken, "producer-token", "", "Producer token")
	cmd.Flags().StringVar(&workerToken, "worker-token", "", "Worker token (JWT)")
	cmd.Flags().BoolVar(&admin, "admin", false, "Set admin for profile")
	cmd.Flags().BoolVar(&noPrompt, "no-prompt", false, "Disable interactive prompts")
	return cmd
}
